// gotop —— 单文件 Linux 服务器资源监控工具
//
// 特性:
//   - 采集 CPU / 内存 / 网络 / 磁盘(IO 与空间) / 负载 等常用指标(默认每 5 秒)
//   - 分钟级聚合落盘(JSONL), 默认保留 7 天历史, 支持回看, 重启不丢失
//   - 内置 Web 页面: 纯标准库实现, 图表由原生 Canvas 绘制, 无任何外部资源
//   - 零第三方依赖的单文件源码: go build -o gotop main.go 即可部署
//
// 运行: ./gotop [-addr :8080] [-data ./gotop-data] [-interval 5s] [-user u -pass p]
// 然后浏览器访问 http://127.0.0.1:8080
package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"math"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const rawWindow = 2 * time.Hour // 原始细粒度采样在内存中保留的时长

// version 版本号: 发布时由构建流程注入(go build -ldflags "-X main.version=1.0.1"),
// 见 .github/workflows/release.yml; 不注入时(本地直接编译)为 dev
var version = "dev"

// ---------- 数据模型 ----------

// Point 一条聚合记录: 分钟级历史点, 也用于图表数据
type Point struct {
	TS        int64   `json:"ts"` // unix 秒
	CPU       float64 `json:"cpu"`
	MemUsed   float64 `json:"mu"`
	MemTotal  float64 `json:"mt"`
	SwapUsed  float64 `json:"su"`
	SwapTotal float64 `json:"st"`
	Rx        float64 `json:"rx"` // 网络速率 bytes/s
	Tx        float64 `json:"tx"`
	Dr        float64 `json:"dr"` // 磁盘 IO 速率 bytes/s
	Dw        float64 `json:"dw"`
	DiskUsed  float64 `json:"du"` // 根分区已用字节
	DiskTotal float64 `json:"dt"`
	Load1     float64 `json:"l1"`
	Load5     float64 `json:"l5"`
	Load15    float64 `json:"l15"`
}

// Mount 挂载点空间用量
type Mount struct {
	Path   string  `json:"p"`
	Device string  `json:"d"`
	FSType string  `json:"f,omitempty"`
	Total  float64 `json:"t"`
	Used   float64 `json:"u"`
}

// IfRate 单网卡速率(实时)
type IfRate struct {
	Name    string  `json:"n"`
	Rx      float64 `json:"rx"`
	Tx      float64 `json:"tx"`
	RxTotal float64 `json:"rxt"`
	TxTotal float64 `json:"txt"`
}

// DiskRate 单块磁盘 IO 速率(实时)
type DiskRate struct {
	Name  string  `json:"n"`
	Read  float64 `json:"r"`
	Write float64 `json:"w"`
}

// Sample 实时采样(包含 Point 全部字段)
type Sample struct {
	Point
	CPUs   []float64  `json:"cpus,omitempty"`
	Mounts []Mount    `json:"mounts,omitempty"`
	Net    []IfRate   `json:"net,omitempty"`
	Disks  []DiskRate `json:"disks,omitempty"`
	Uptime float64    `json:"up"`
}

// HostInfo 主机静态信息
type HostInfo struct {
	Hostname  string `json:"hostname"`
	OS        string `json:"os"`
	Kernel    string `json:"kernel"`
	Arch      string `json:"arch"`
	Cores     int    `json:"cores"` // 逻辑处理器数
	Start     string `json:"start"`
	Version   string `json:"version"`
	Interval  int    `json:"interval"`
	KeepHours int    `json:"keep_hours"`

	CPUModel  string   `json:"cpu_model"`
	PhysCores int      `json:"phys_cores"` // 物理核数, 无法识别为 0
	MemTotal  float64  `json:"mem_total"`
	SwapTotal float64  `json:"swap_total"`
	Nics      []Nic    `json:"nics,omitempty"`
	Disks     []HwDisk `json:"disks,omitempty"`
}

// Nic 网卡及其 IP 地址
type Nic struct {
	Name string   `json:"n"`
	MAC  string   `json:"mac,omitempty"`
	IPs  []string `json:"ips,omitempty"` // 如 192.168.1.10/24
	Up   bool     `json:"up"`
}

// HwDisk 整盘硬件信息
type HwDisk struct {
	Name  string  `json:"n"`
	Model string  `json:"model,omitempty"`
	Size  float64 `json:"size"` // 字节
	SSD   bool    `json:"ssd,omitempty"`
}

// ---------- 通用小工具 ----------

func readFile(path string) ([]byte, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	return b, true
}

func minU64(a, b uint64) uint64 {
	if a < b {
		return a
	}
	return b
}

func utsStr(a *[65]int8) string {
	b := make([]byte, 0, 65)
	for _, c := range a {
		if c == 0 {
			break
		}
		b = append(b, byte(c))
	}
	return string(b)
}

// ---------- /proc 解析 ----------

type cpuT struct {
	idle  uint64 // idle + iowait
	total uint64 // 所有时间片
}

func cpuTFromFields(fs []string) cpuT {
	// 顺序: user nice system idle iowait irq softirq steal
	v := make([]uint64, 8)
	for i := 0; i < 8 && i < len(fs); i++ {
		v[i], _ = strconv.ParseUint(fs[i], 10, 64)
	}
	return cpuT{
		idle:  v[3] + v[4],
		total: v[0] + v[1] + v[2] + v[3] + v[4] + v[5] + v[6] + v[7],
	}
}

func parseProcStat(b []byte) (cpuT, []cpuT, error) {
	var total cpuT
	var per []cpuT
	found := false
	for _, ln := range strings.Split(string(b), "\n") {
		f := strings.Fields(ln)
		if len(f) < 5 {
			continue
		}
		if f[0] == "cpu" {
			total = cpuTFromFields(f[1:])
			found = true
		} else if strings.HasPrefix(f[0], "cpu") && len(f[0]) > 3 {
			if _, err := strconv.Atoi(f[0][3:]); err == nil {
				per = append(per, cpuTFromFields(f[1:]))
			}
		}
	}
	if !found {
		return total, per, errors.New("no cpu line in /proc/stat")
	}
	return total, per, nil
}

// cpuPct 两次采样间 CPU 使用率(0~100)
func cpuPct(prev, cur cpuT, _ float64) float64 {
	if cur.total <= prev.total {
		return 0
	}
	dTotal := cur.total - prev.total
	dIdle := cur.idle - prev.idle
	if prev.idle > cur.idle { // 计数器回绕等异常
		dIdle = 0
	}
	p := 100 * float64(dTotal-dIdle) / float64(dTotal)
	if p < 0 {
		p = 0
	}
	if p > 100 {
		p = 100
	}
	return p
}

// parseMemInfo 返回: MemTotal, MemAvailable, SwapTotal, SwapFree (字节)
func parseMemInfo(b []byte) (uint64, uint64, uint64, uint64, error) {
	if len(b) == 0 {
		return 0, 0, 0, 0, errors.New("empty meminfo")
	}
	kv := make(map[string]uint64, 32)
	for _, ln := range strings.Split(string(b), "\n") {
		ci := strings.IndexByte(ln, ':')
		if ci < 0 {
			continue
		}
		f := strings.Fields(ln[ci+1:])
		if len(f) == 0 {
			continue
		}
		v, err := strconv.ParseUint(f[0], 10, 64)
		if err != nil {
			continue
		}
		kv[strings.TrimSpace(ln[:ci])] = v * 1024 // 单位 kB → 字节
	}
	mt := kv["MemTotal"]
	if mt == 0 {
		return 0, 0, 0, 0, errors.New("no MemTotal")
	}
	ma, ok := kv["MemAvailable"]
	if !ok { // 老内核回退估算
		ma = kv["MemFree"] + kv["Buffers"] + kv["Cached"]
		if kv["Shmem"] > 0 && ma > kv["Shmem"] {
			ma -= kv["Shmem"]
		}
	}
	return mt, ma, kv["SwapTotal"], kv["SwapFree"], nil
}

type ifCount struct {
	Name   string
	Rx, Tx uint64
}

func parseNetDev(b []byte) []ifCount {
	if len(b) == 0 {
		return nil
	}
	var out []ifCount
	for i, ln := range strings.Split(string(b), "\n") {
		if i < 2 { // 前两行是表头
			continue
		}
		ci := strings.IndexByte(ln, ':')
		if ci < 0 {
			continue
		}
		f := strings.Fields(ln[ci+1:])
		if len(f) < 9 {
			continue
		}
		rx, _ := strconv.ParseUint(f[0], 10, 64)
		tx, _ := strconv.ParseUint(f[8], 10, 64)
		out = append(out, ifCount{Name: strings.TrimSpace(ln[:ci]), Rx: rx, Tx: tx})
	}
	return out
}

// virtualIf 是否为回环/虚拟网卡(聚合速率中排除, 明细中仍展示)
var virtualPrefixes = []string{
	"lo", "veth", "docker", "br-", "virbr", "vnet", "tap", "tun",
	"kube", "cali", "flannel", "cni", "cilium", "podman", "wg",
	"zt", "tailscale", "ns-", "ifb",
}

func virtualIf(name string) bool {
	for _, p := range virtualPrefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// parseDiskStats 解析 /proc/diskstats, 仅保留整盘(排除回环/虚拟设备与分区)
func parseDiskStats(b []byte) map[string][2]uint64 {
	if len(b) == 0 {
		return nil
	}
	var names []string
	m := make(map[string][2]uint64, 16)
	for _, ln := range strings.Split(string(b), "\n") {
		f := strings.Fields(ln)
		if len(f) < 10 {
			continue
		}
		name := f[2]
		r, _ := strconv.ParseUint(f[5], 10, 64) // 读扇区数
		w, _ := strconv.ParseUint(f[9], 10, 64) // 写扇区数
		if _, exists := m[name]; !exists {
			names = append(names, name)
		}
		m[name] = [2]uint64{r, w}
	}
	set := make(map[string]bool, len(m))
	for n := range m {
		set[n] = true
	}
	out := make(map[string][2]uint64, len(m))
	for _, name := range names {
		if isVirtualDisk(name) || isPartitionName(name, set) {
			continue
		}
		out[name] = m[name]
	}
	return out
}

var diskVirtualPrefixes = []string{"loop", "ram", "dm-", "md", "sr", "zram", "fd", "sg", "nbd"}

func isVirtualDisk(name string) bool {
	for _, p := range diskVirtualPrefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// isPartitionName 分区识别: sda1→sda, nvme0n1p1→nvme0n1, mmcblk0p1→mmcblk0
func isPartitionName(name string, set map[string]bool) bool {
	last := name[len(name)-1]
	if last < '0' || last > '9' {
		return false
	}
	i := len(name)
	for i > 0 && name[i-1] >= '0' && name[i-1] <= '9' {
		i--
	}
	base := name[:i]
	if set[base] {
		return true
	}
	if len(base) > 0 && base[len(base)-1] == 'p' && set[base[:len(base)-1]] {
		return true
	}
	return false
}

func parseLoadavg(b []byte) (l1, l5, l15 float64, err error) {
	f := strings.Fields(string(b))
	if len(f) < 3 {
		return 0, 0, 0, errors.New("bad loadavg")
	}
	l1, _ = strconv.ParseFloat(f[0], 64)
	l5, _ = strconv.ParseFloat(f[1], 64)
	l15, _ = strconv.ParseFloat(f[2], 64)
	return
}

func parseUptime(b []byte) float64 {
	f := strings.Fields(string(b))
	if len(f) == 0 {
		return 0
	}
	up, _ := strconv.ParseFloat(f[0], 64)
	return up
}

var allowedFS = map[string]bool{
	"ext2": true, "ext3": true, "ext4": true, "xfs": true, "btrfs": true,
	"f2fs": true, "reiserfs": true, "jfs": true, "zfs": true,
	"vfat": true, "exfat": true, "ntfs": true, "ntfs3": true, "fuseblk": true,
	"overlay": true, "minix": true,
}

func unescapeMountPath(p string) string {
	return strings.NewReplacer(`\040`, " ", `\011`, "\t", `\134`, `\`).Replace(p)
}

// readMounts 真实文件系统挂载点及空间用量(statfs)
func readMounts() []Mount {
	b, ok := readFile("/proc/mounts")
	if !ok {
		return nil
	}
	var out []Mount
	seenDev := map[string]bool{}
	seenPath := map[string]bool{}
	for _, ln := range strings.Split(string(b), "\n") {
		f := strings.Fields(ln)
		if len(f) < 3 {
			continue
		}
		dev, mp, fs := f[0], unescapeMountPath(f[1]), f[2]
		if !allowedFS[fs] || seenPath[mp] || (seenDev[dev] && dev != "overlay") {
			continue
		}
		var st syscall.Statfs_t
		if syscall.Statfs(mp, &st) != nil {
			continue
		}
		total := float64(st.Blocks) * float64(st.Bsize)
		if total <= 0 {
			continue
		}
		used := (float64(st.Blocks) - float64(st.Bfree)) * float64(st.Bsize)
		out = append(out, Mount{Path: mp, Device: dev, FSType: fs, Total: total, Used: used})
		seenDev[dev] = true
		seenPath[mp] = true
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

func parseOSRelease(b []byte) string {
	for _, ln := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(ln, "PRETTY_NAME=") {
			return strings.Trim(strings.TrimPrefix(ln, "PRETTY_NAME="), `"`)
		}
	}
	return ""
}

// parseCPUInfo 返回 CPU 型号, 物理核数(无法识别为 0), 逻辑处理器数
func parseCPUInfo(b []byte) (model string, phys, logical int) {
	perSocket := map[string]int{} // 插槽 id → 该插槽物理核数
	socket := ""
	for _, ln := range strings.Split(string(b), "\n") {
		ci := strings.IndexByte(ln, ':')
		if ci < 0 {
			continue
		}
		key, val := strings.TrimSpace(ln[:ci]), strings.TrimSpace(ln[ci+1:])
		switch key {
		case "processor":
			logical++
		case "model name":
			if model == "" {
				model = val
			}
		case "Hardware": // 部分 ARM 平台没有 model name
			if model == "" {
				model = val
			}
		case "physical id":
			socket = val
		case "cpu cores":
			if n, err := strconv.Atoi(val); err == nil && n > perSocket[socket] {
				perSocket[socket] = n
			}
		}
	}
	for _, n := range perSocket {
		phys += n
	}
	if phys > logical {
		phys = 0
	}
	return
}

// hwDisks 整盘硬件清单: 容量取自 /proc/partitions, 型号取自 /sys/block
func hwDisks() []HwDisk {
	b, ok := readFile("/proc/partitions")
	if !ok {
		return nil
	}
	type ent struct {
		name   string
		blocks uint64 // 单位 KB
	}
	set := map[string]bool{}
	var ents []ent
	for _, ln := range strings.Split(string(b), "\n") {
		f := strings.Fields(ln)
		if len(f) < 4 {
			continue
		}
		blocks, err := strconv.ParseUint(f[2], 10, 64)
		if err != nil {
			continue
		}
		set[f[3]] = true
		ents = append(ents, ent{f[3], blocks})
	}
	var out []HwDisk
	for _, e := range ents {
		if isVirtualDisk(e.name) || isPartitionName(e.name, set) {
			continue
		}
		d := HwDisk{Name: e.name, Size: float64(e.blocks) * 1024}
		if mb, ok := readFile("/sys/block/" + e.name + "/device/model"); ok {
			d.Model = strings.Join(strings.Fields(string(mb)), " ")
		}
		if rb, ok := readFile("/sys/block/" + e.name + "/queue/rotational"); ok && strings.TrimSpace(string(rb)) == "0" {
			d.SSD = true
		}
		out = append(out, d)
	}
	return out
}

// nics 物理网卡(排除回环/虚拟网卡)及其地址: 优先展示 IPv4, 没有 IPv4 时展示非链路本地 IPv6
func nics() []Nic {
	ifs, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []Nic
	for _, ifc := range ifs {
		if virtualIf(ifc.Name) {
			continue
		}
		n := Nic{Name: ifc.Name, MAC: ifc.HardwareAddr.String(), Up: ifc.Flags&net.FlagUp != 0}
		addrs, _ := ifc.Addrs()
		var v6 []string
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok || ipn.IP == nil {
				continue
			}
			if len(ipn.IP) == 16 && ipn.IP.To4() == nil {
				if !ipn.IP.IsLinkLocalUnicast() {
					v6 = append(v6, ipn.String())
				}
			} else {
				n.IPs = append(n.IPs, ipn.String())
			}
		}
		if len(n.IPs) == 0 {
			n.IPs = v6
		}
		out = append(out, n)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// ---------- 聚合工具 ----------

func addPoint(dst *Point, src Point) {
	dst.CPU += src.CPU
	dst.MemUsed += src.MemUsed
	dst.MemTotal += src.MemTotal
	dst.SwapUsed += src.SwapUsed
	dst.SwapTotal += src.SwapTotal
	dst.Rx += src.Rx
	dst.Tx += src.Tx
	dst.Dr += src.Dr
	dst.Dw += src.Dw
	dst.DiskUsed += src.DiskUsed
	dst.DiskTotal += src.DiskTotal
	dst.Load1 += src.Load1
	dst.Load5 += src.Load5
	dst.Load15 += src.Load15
}

func scalePoint(p *Point, k float64) {
	p.CPU *= k
	p.MemUsed *= k
	p.MemTotal *= k
	p.SwapUsed *= k
	p.SwapTotal *= k
	p.Rx *= k
	p.Tx *= k
	p.Dr *= k
	p.Dw *= k
	p.DiskUsed *= k
	p.DiskTotal *= k
	p.Load1 *= k
	p.Load5 *= k
	p.Load15 *= k
}

// downsample 把点数压缩到 max 以内: 每组最多 size 个相邻点取平均, 时间戳取组内末点.
// 相邻点间隔超过 gap 秒视为数据缺口(服务停机等), 缺口两侧不合并进同一组. 返回结果和实际组大小
func downsample(pts []Point, max int, gap int64) ([]Point, int) {
	if max <= 0 || len(pts) <= max {
		return pts, 1
	}
	for size := int(math.Ceil(float64(len(pts)) / float64(max))); ; size++ {
		out := groupPoints(pts, size, gap)
		if len(out) <= max || size >= len(pts) { // 缺口很多时组数可能超出上限, 加大组大小重试
			return out, size
		}
	}
}

func groupPoints(pts []Point, size int, gap int64) []Point {
	out := make([]Point, 0, len(pts)/size+1)
	for i := 0; i < len(pts); {
		j := i + 1
		for j < len(pts) && j-i < size && pts[j].TS-pts[j-1].TS <= gap {
			j++
		}
		var p Point
		for _, q := range pts[i:j] {
			addPoint(&p, q)
		}
		scalePoint(&p, 1.0/float64(j-i))
		p.TS = pts[j-1].TS
		out = append(out, p)
		i = j
	}
	return out
}

// ---------- 监控核心 ----------

type Monitor struct {
	mu        sync.RWMutex
	dataDir   string
	interval  time.Duration
	bucket    time.Duration
	keep      time.Duration
	rawCap    int
	startTime time.Time

	raw    []Sample // 原始采样(内存, 约 2 小时)
	minute []Point  // 分钟级历史(磁盘加载+实时追加)
	latest Sample

	accTS    int64
	accFirst int64 // 当前聚合桶内第一个采样的时间(与已落盘的半桶合并时用于加权)
	acc      Point
	accN     int
	accHas   bool

	baseOK bool // 是否已建立速率类指标的基线(首次采集只建基线, 不入库)

	prevCPUOK  bool
	prevCPU    cpuT
	prevCPUper []cpuT
	prevCPUT   time.Time

	prevNet  map[string][2]uint64
	prevNetT time.Time

	prevDisk  map[string][2]uint64
	prevDiskT time.Time
}

// collect 采集一次并入库. 首次采集没有前值可比, CPU 使用率与网络/磁盘速率全为 0,
// 只用来建立基线并提供内存/磁盘空间/负载等即时指标, 不进入历史
func (m *Monitor) collect() {
	now := time.Now()
	s := Sample{Uptime: parseUptime(mustRead("/proc/uptime"))}
	s.TS = now.Unix()

	// CPU(总体 + 每核)
	if total, per, err := parseProcStat(mustRead("/proc/stat")); err == nil {
		if m.prevCPUOK {
			dt := now.Sub(m.prevCPUT).Seconds()
			if dt <= 0 {
				dt = m.interval.Seconds()
			}
			s.CPU = cpuPct(m.prevCPU, total, dt)
			n := len(per)
			if len(m.prevCPUper) < n {
				n = len(m.prevCPUper)
			}
			s.CPUs = make([]float64, n)
			for i := 0; i < n; i++ {
				s.CPUs[i] = cpuPct(m.prevCPUper[i], per[i], dt)
			}
		}
		m.prevCPU, m.prevCPUper, m.prevCPUT, m.prevCPUOK = total, per, now, true
	}

	// 内存
	if mt, ma, st, sf, err := parseMemInfo(mustRead("/proc/meminfo")); err == nil {
		s.MemTotal = float64(mt)
		s.MemUsed = float64(mt - minU64(ma, mt))
		s.SwapTotal = float64(st)
		s.SwapUsed = float64(st - minU64(sf, st))
	}

	// 网络(聚合排除回环/常见虚拟网卡)
	if ifs := parseNetDev(mustRead("/proc/net/dev")); len(ifs) > 0 {
		dt := now.Sub(m.prevNetT).Seconds()
		var aggRx, aggTx float64
		list := make([]IfRate, 0, len(ifs))
		prev := m.prevNet
		for _, it := range ifs {
			var rxr, txr float64
			if p, ok := prev[it.Name]; ok && dt > 0 && it.Rx >= p[0] && it.Tx >= p[1] {
				rxr = float64(it.Rx-p[0]) / dt
				txr = float64(it.Tx-p[1]) / dt
			}
			if !virtualIf(it.Name) {
				aggRx += rxr
				aggTx += txr
			}
			list = append(list, IfRate{Name: it.Name, Rx: rxr, Tx: txr, RxTotal: float64(it.Rx), TxTotal: float64(it.Tx)})
		}
		s.Rx, s.Tx = aggRx, aggTx
		s.Net = list
		np := make(map[string][2]uint64, len(ifs))
		for _, it := range ifs {
			np[it.Name] = [2]uint64{it.Rx, it.Tx}
		}
		m.prevNet, m.prevNetT = np, now
	}

	// 磁盘 IO(整盘)
	if dks := parseDiskStats(mustRead("/proc/diskstats")); len(dks) > 0 {
		dt := now.Sub(m.prevDiskT).Seconds()
		var dr, dw float64
		list := make([]DiskRate, 0, len(dks))
		for name, c := range dks {
			var rr, ww float64
			if p, ok := m.prevDisk[name]; ok && dt > 0 && c[0] >= p[0] && c[1] >= p[1] {
				rr = float64(c[0]-p[0]) * 512 / dt // 扇区 → 字节
				ww = float64(c[1]-p[1]) * 512 / dt
			}
			dr += rr
			dw += ww
			list = append(list, DiskRate{Name: name, Read: rr, Write: ww})
		}
		sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
		s.Dr, s.Dw = dr, dw
		s.Disks = list
		m.prevDisk, m.prevDiskT = dks, now
	}

	// 磁盘空间
	if mounts := readMounts(); len(mounts) > 0 {
		s.Mounts = mounts
		for _, mt := range mounts {
			if mt.Path == "/" {
				s.DiskUsed, s.DiskTotal = mt.Used, mt.Total
				break
			}
		}
		if s.DiskTotal == 0 {
			s.DiskUsed, s.DiskTotal = mounts[0].Used, mounts[0].Total
		}
	}

	// 负载
	if l1, l5, l15, err := parseLoadavg(mustRead("/proc/loadavg")); err == nil {
		s.Load1, s.Load5, s.Load15 = l1, l5, l15
	}

	if !m.baseOK {
		m.mu.Lock()
		m.latest = s
		m.mu.Unlock()
		m.baseOK = true
		return
	}
	m.store(s)
}

func mustRead(path string) []byte {
	b, _ := readFile(path)
	return b
}

// store 写入内存环形缓冲, 并按聚合粒度累积
func (m *Monitor) store(s Sample) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.latest = s
	m.raw = append(m.raw, s)
	if len(m.raw) > m.rawCap {
		d := len(m.raw) - m.rawCap
		copy(m.raw, m.raw[d:])
		m.raw = m.raw[:len(m.raw)-d]
	}

	bsec := int64(m.bucket.Seconds())
	b := s.TS / bsec * bsec
	if m.accHas && b != m.accTS {
		m.finalizeLocked()
	}
	if !m.accHas {
		m.acc = s.Point
		m.accN = 1
		m.accTS = b
		m.accFirst = s.TS
		m.accHas = true
	} else {
		addPoint(&m.acc, s.Point)
		m.accN++
	}
}

// finalizeLocked 把当前聚合桶写为一条历史记录(调用方需持有写锁)
func (m *Monitor) finalizeLocked() {
	p := m.acc
	scalePoint(&p, 1.0/float64(m.accN))
	p.TS = m.accTS
	p = m.putPoint(p) // 合并时返回合并后的点, 落盘与内存保持一致
	m.persistPoint(p)

	maxLen := int(m.keep.Seconds()/m.bucket.Seconds()) + 128
	if len(m.minute) > maxLen {
		m.minute = m.minute[len(m.minute)-maxLen:]
	}
	m.accHas = false
}

// putPoint 按时间顺序把一条聚合点放入内存历史, 返回最终存入的点. 同一时间戳已有点时按各自覆盖的
// 时长加权合并, 保证同一分钟只有一个点. 典型场景: 程序在同一分钟内重启, 退出时落盘的半桶覆盖这一
// 分钟的前段, 本进程的半桶覆盖后段; 或系统时钟回拨导致同一分钟被聚合了两次
func (m *Monitor) putPoint(p Point) Point {
	i := sort.Search(len(m.minute), func(i int) bool { return m.minute[i].TS >= p.TS })
	if i == len(m.minute) || m.minute[i].TS != p.TS {
		m.minute = append(m.minute, Point{})
		copy(m.minute[i+1:], m.minute[i:])
		m.minute[i] = p
		return p
	}
	bsec, isec := m.bucket.Seconds(), m.interval.Seconds()
	// 每个采样代表其之前一个采集间隔: 当前桶覆盖的时长 = 桶结束 − 首个采样 + 一个采集间隔
	wNew := float64(m.accTS) + bsec - float64(m.accFirst) + isec
	if wNew < isec {
		wNew = isec
	}
	if wNew >= bsec {
		m.minute[i] = p // 当前桶已覆盖整分钟, 直接替换
		return p
	}
	k := wNew / bsec
	old := m.minute[i]
	scalePoint(&old, 1-k)
	scalePoint(&p, k)
	addPoint(&old, p)
	old.TS = p.TS
	m.minute[i] = old
	return old
}

// flushPending 退出时把未满一个聚合桶的数据落盘
func (m *Monitor) flushPending() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.accHas {
		m.finalizeLocked()
	}
}

// persistPoint 追加一条 JSONL 到按日期命名的文件
func (m *Monitor) persistPoint(p Point) {
	name := filepath.Join(m.dataDir, time.Unix(p.TS, 0).Format("2006-01-02")+".jsonl")
	b, err := json.Marshal(p)
	if err != nil {
		return
	}
	f, err := os.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		log.Printf("写入历史数据失败(%s): %v", name, err)
		return
	}
	defer f.Close()
	if _, err := f.Write(append(b, '\n')); err != nil {
		log.Printf("写入历史数据失败(%s): %v", name, err)
		return
	}
	// 每分钟一次 fsync, 保证非正常退出(断电/被 kill)时已保存的分钟不丢
	if err := f.Sync(); err != nil {
		log.Printf("历史数据落盘失败(%s): %v", name, err)
	}
}

// cleanupOldFiles 删除超过保留期的数据文件
func (m *Monitor) cleanupOldFiles() {
	entries, err := os.ReadDir(m.dataDir)
	if err != nil {
		return
	}
	// 文件按天命名: 这一天的结束时刻也已超出保留期才删除
	cut := time.Now().Add(-m.keep)
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".jsonl") || len(name) < 16 {
			continue
		}
		day, err := time.ParseInLocation("2006-01-02", name[:10], time.Local)
		if err != nil {
			continue
		}
		if !day.AddDate(0, 0, 1).After(cut) {
			if rmErr := os.Remove(filepath.Join(m.dataDir, name)); rmErr == nil {
				log.Printf("已清理过期数据文件: %s", name)
			}
		}
	}
}

// repairTail 修复上次异常退出留下的残缺行: 文件末尾不是换行时补一个换行,
// 否则之后追加的第一条记录会接在残缺行后面, 两条一起解析失败
func (m *Monitor) repairTail() {
	entries, err := os.ReadDir(m.dataDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".jsonl") {
			continue
		}
		f, err := os.OpenFile(filepath.Join(m.dataDir, name), os.O_RDWR, 0o644)
		if err != nil {
			continue
		}
		st, err := f.Stat()
		var last [1]byte
		if err == nil && st.Size() > 0 {
			if _, rerr := f.ReadAt(last[:], st.Size()-1); rerr == nil && last[0] != '\n' {
				if _, werr := f.WriteAt([]byte{'\n'}, st.Size()); werr != nil {
					log.Printf("修复数据文件失败(%s): %v", name, werr)
				} else if serr := f.Sync(); serr != nil {
					log.Printf("修复数据文件失败(%s): %v", name, serr)
				} else {
					log.Printf("已修复数据文件末尾的残缺行: %s", name)
				}
			}
		}
		f.Close()
	}
}

// loadHistory 启动时加载保留期内的历史数据
func (m *Monitor) loadHistory() {
	m.cleanupOldFiles()
	m.repairTail()
	cutoff := time.Now().Add(-m.keep).Unix()
	maxTS := time.Now().Unix() + 300
	entries, err := os.ReadDir(m.dataDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".jsonl") || len(name) < 16 {
			continue
		}
		if _, perr := time.ParseInLocation("2006-01-02", name[:10], time.Local); perr != nil {
			continue
		}
		b, rerr := os.ReadFile(filepath.Join(m.dataDir, name))
		if rerr != nil {
			continue
		}
		for _, ln := range strings.Split(string(b), "\n") {
			ln = strings.TrimSpace(ln)
			if ln == "" {
				continue
			}
			var p Point
			if json.Unmarshal([]byte(ln), &p) == nil && p.TS >= cutoff && p.TS <= maxTS {
				m.minute = append(m.minute, p)
			}
		}
	}
	sort.Slice(m.minute, func(i, j int) bool { return m.minute[i].TS < m.minute[j].TS })
	if len(m.minute) > 1 { // 去重: 同一时间戳有多条(半桶合并后会再追加一条)时, 以后写入的为准
		out := m.minute[:1]
		for _, p := range m.minute[1:] {
			if p.TS == out[len(out)-1].TS {
				out[len(out)-1] = p
			} else {
				out = append(out, p)
			}
		}
		m.minute = out
	}
	if n := len(m.minute); n > 0 {
		log.Printf("已加载 %d 条历史记录 (%s ~ %s)", n,
			time.Unix(m.minute[0].TS, 0).Format("01-02 15:04"),
			time.Unix(m.minute[n-1].TS, 0).Format("01-02 15:04"))
	}
}

// ---------- HTTP ----------

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(v)
}

func makeGuard(user, pass string) func(http.HandlerFunc) http.HandlerFunc {
	return func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if user == "" {
				next(w, r)
				return
			}
			u, p, ok := r.BasicAuth()
			if !ok || subtle.ConstantTimeCompare([]byte(u+":"+p), []byte(user+":"+pass)) != 1 {
				w.Header().Set("WWW-Authenticate", `Basic realm="gotop"`)
				http.Error(w, "401 Unauthorized", http.StatusUnauthorized)
				return
			}
			next(w, r)
		}
	}
}

func handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/favicon.ico" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte(indexHTML))
}

func (m *Monitor) handleNow(w http.ResponseWriter, _ *http.Request) {
	m.mu.RLock()
	s := m.latest
	m.mu.RUnlock()
	writeJSON(w, s)
}

func (m *Monitor) handleHost(w http.ResponseWriter, _ *http.Request) {
	h := HostInfo{
		Cores:     runtime.NumCPU(),
		Start:     m.startTime.Format(time.RFC3339),
		Version:   version,
		Interval:  int(m.interval.Seconds()),
		KeepHours: int(m.keep.Hours()),
	}
	if n, err := os.Hostname(); err == nil {
		h.Hostname = n
	}
	var u syscall.Utsname
	if syscall.Uname(&u) == nil {
		h.Kernel = utsStr(&u.Release)
		h.Arch = utsStr(&u.Machine)
	}
	if b, ok := readFile("/etc/os-release"); ok {
		h.OS = parseOSRelease(b)
	}
	h.CPUModel, h.PhysCores, _ = parseCPUInfo(mustRead("/proc/cpuinfo"))
	if mt, _, st, _, err := parseMemInfo(mustRead("/proc/meminfo")); err == nil {
		h.MemTotal, h.SwapTotal = float64(mt), float64(st)
	}
	h.Nics, h.Disks = nics(), hwDisks()
	writeJSON(w, h)
}

func (m *Monitor) handleHistory(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	now := time.Now().Unix()
	end, start := now, now-3600
	if v := q.Get("range"); v != "" {
		sec, err := strconv.ParseInt(v, 10, 64)
		if err != nil || sec <= 0 {
			http.Error(w, "range 参数无效", http.StatusBadRequest)
			return
		}
		start = end - sec
	}
	if v := q.Get("start"); v != "" {
		if ts, err := strconv.ParseInt(v, 10, 64); err == nil {
			start = ts
		}
	}
	if v := q.Get("end"); v != "" {
		if ts, err := strconv.ParseInt(v, 10, 64); err == nil && ts <= now+60 {
			end = ts
		}
	}
	maxPts := 900
	if v := q.Get("max"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 10 && n <= 5000 {
			maxPts = n
		}
	}
	keepSec := int64(m.keep.Seconds())
	if end-start > keepSec {
		start = end - keepSec
	}
	if end-start < 30 {
		start = end - 30
	}
	if start < 0 {
		start = 0
	}

	m.mu.RLock()
	var pts []Point
	rawUsed, hasMinute := false, false
	rawWin := int64(rawWindow.Seconds())
	// 查询窗口较短且较新时用内存里的细粒度原始采样; 程序重启之前、原始采样没覆盖到的窗口前段
	// 用分钟级历史补齐(只取时间戳早于首个原始采样的点, 两种粒度互不重叠)
	if end-start <= rawWin && end > now-rawWin && len(m.raw) > 0 {
		rawStart := m.raw[0].TS
		for i := range m.minute {
			if ts := m.minute[i].TS; ts >= start && ts <= end && ts < rawStart {
				pts = append(pts, m.minute[i])
				hasMinute = true
			}
		}
		for i := range m.raw {
			if ts := m.raw[i].TS; ts >= start && ts <= end {
				pts = append(pts, m.raw[i].Point)
				rawUsed = true
			}
		}
		if !rawUsed {
			pts, hasMinute = nil, false // 窗口内没有原始采样, 整个窗口都用分钟级数据
		}
	}
	if !rawUsed {
		for i := range m.minute {
			if m.minute[i].TS >= start && m.minute[i].TS <= end {
				pts = append(pts, m.minute[i])
			}
		}
	}
	// 返回给前端的点间隔(前端据此判断数据缺口): 降采样之后相邻点的间隔是 bucket 的整数倍,
	// 必须如实返回, 否则前端会把每个点都当成缺口
	bucketSecs := int(m.bucket.Seconds())
	if rawUsed && !hasMinute {
		bucketSecs = int(math.Ceil(m.interval.Seconds()))
	}
	m.mu.RUnlock()

	pts, size := downsample(pts, maxPts, int64(3*bucketSecs))
	if size > 1 {
		bucketSecs *= size
	}
	if pts == nil {
		pts = []Point{}
	}
	writeJSON(w, map[string]any{
		"points": pts, "raw": rawUsed, "now": now,
		"count": len(pts), "bucket": bucketSecs, "keep_hours": int(m.keep.Hours()),
	})
}

// ---------- 内嵌 Web 页面(纯原生 JS/CSS, 无外部资源) ----------

const indexHTML = `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>gotop 服务器监控</title>
<style>
*{box-sizing:border-box;margin:0;padding:0}
body{background:#0f172a;color:#e2e8f0;font:14px/1.5 system-ui,-apple-system,"Segoe UI","PingFang SC","Microsoft YaHei",sans-serif;padding-bottom:36px}
header{display:flex;justify-content:space-between;align-items:baseline;flex-wrap:wrap;gap:8px 22px;padding:13px 22px;background:#0b1220;border-bottom:1px solid #1e293b;position:sticky;top:0;z-index:10}
.hl{display:flex;align-items:baseline;gap:14px;flex-wrap:wrap}
header h1{font-size:18px;color:#38bdf8}
#hostinfo{color:#94a3b8;font-size:13px}
#uptime{color:#94a3b8;font-size:13px;font-variant-numeric:tabular-nums}
#conf{color:#64748b;font-size:12px}
#tick{font-size:12px;color:#64748b;white-space:nowrap;margin-left:auto}
main{max-width:1280px;margin:0 auto;padding:16px}
.cards{display:grid;grid-template-columns:repeat(auto-fit,minmax(360px,1fr));gap:14px}
.card{background:#16213a;border:1px solid #233350;border-radius:10px;padding:14px 16px;min-width:0}
.card h3{font-size:13px;color:#94a3b8;margin-bottom:8px;font-weight:600}
.big{font-size:26px;font-weight:700;color:#38bdf8}
.bar{height:8px;background:rgba(148,163,184,.15);border-radius:4px;overflow:hidden;margin:8px 0}
.bar i{display:block;height:100%;width:0;background:#38bdf8;border-radius:4px;transition:width .4s}
.bar.sm{height:6px;margin:0}
.membar i{background:#a78bfa}
.swapbar i{background:#f472b6}
.bar.danger i{background:#ef4444}
.sub{color:#94a3b8;font-size:12px;margin-top:4px}
.spark{width:100%;height:56px;display:block;margin-top:8px}
.cores{display:flex;gap:3px;height:42px;margin-top:8px}
.core{flex:1;background:rgba(148,163,184,.12);border-radius:2px;position:relative;overflow:hidden}
.core i{position:absolute;bottom:0;left:0;width:100%;background:#38bdf8}
.swaprow{display:flex;align-items:center;gap:8px;margin-top:6px}
.swaprow .bar{flex:1}
.netrow{display:flex;gap:8px;align-items:baseline;margin-top:8px;font-size:14px;flex-wrap:wrap}
.netrow b{color:#34d399;font-weight:600;margin-right:10px}
.netrow b.up{color:#fbbf24}
.arr{color:#64748b;font-size:12px}
table.mini-t{width:100%;border-collapse:collapse;font-size:12px;margin-top:8px}
.mini-t td,.mini-t th{padding:3px 4px;text-align:left;color:#cbd5e1;border-bottom:1px solid rgba(148,163,184,.08);white-space:nowrap}
.mini-t th{color:#64748b;font-weight:500}
.mini-t.cfg{table-layout:fixed;margin-top:0}
.cfg col.c-lb{width:38px}
.cfg col.c-nm{width:78px}
.cfg col.c-sz{width:84px}
.cfg td{overflow:hidden;text-overflow:ellipsis}
.cfg .sz{text-align:right}
.cfg .v{color:#e2e8f0;font-weight:600}
.cfg .dim{color:#94a3b8}
.load3{display:flex;gap:14px}
.load3>div{flex:1;min-width:0}
.load3 .big{font-variant-numeric:tabular-nums}
.load3 .bar{margin:2px 0 0}
.load3 span{display:block;font-size:11px;color:#64748b;line-height:1.5}
.hist-head{display:flex;justify-content:space-between;align-items:center;margin:22px 0 10px;flex-wrap:wrap;gap:8px}
.hist-head h2{font-size:16px}
.rangeswrap{display:flex;align-items:center;gap:10px;flex-wrap:wrap}
.ranges button{background:#1e293b;color:#cbd5e1;border:1px solid #334155;padding:5px 13px;border-radius:6px;cursor:pointer;font-size:13px;margin-left:6px}
.ranges button:first-child{margin-left:0}
.ranges button.on{background:#38bdf8;color:#0b1220;border-color:#38bdf8;font-weight:600}
#updated{color:#64748b;font-size:12px}
.chartcard{background:#16213a;border:1px solid #233350;border-radius:10px;padding:12px 14px;margin-bottom:14px}
.ch-h{margin-bottom:4px}
.chartcard h4{font-size:13px;color:#94a3b8;display:inline-block;margin-right:14px;font-weight:600}
.lgs .lg{margin-right:14px;font-size:12px;color:#cbd5e1}
.lgs .lg i{display:inline-block;width:10px;height:10px;border-radius:2px;margin-right:5px;vertical-align:-1px}
canvas.chart{width:100%;height:230px;display:block}
#tt{position:fixed;display:none;background:rgba(11,18,32,.95);border:1px solid #334155;border-radius:6px;padding:8px 11px;font-size:12px;z-index:50;pointer-events:none;box-shadow:0 4px 16px rgba(0,0,0,.4)}
#tt .ttt{color:#94a3b8;margin-bottom:3px}
#tt .tti{display:inline-block;width:8px;height:8px;border-radius:2px;margin-right:6px}
#tt b{color:#e2e8f0}
footer{max-width:1280px;margin:8px auto 0;color:#475569;font-size:12px;text-align:center}
</style>
</head>
<body>
<header>
  <div class="hl">
    <h1>&#128202; gotop</h1>
    <span id="hostinfo">正在加载主机信息...</span>
    <span id="uptime">-</span>
    <span id="conf">-</span>
  </div>
  <span id="tick">-</span>
</header>
<main>
  <section class="cards">
    <div class="card">
      <h3>服务器配置</h3>
      <div id="hw"><div class="sub">正在加载...</div></div>
    </div>
    <div class="card">
      <h3>负载</h3>
      <div class="load3">
        <div><div class="big" id="l1">--</div><div class="bar"><i id="l1-bar"></i></div><span>1 分钟</span></div>
        <div><div class="big" id="l5">--</div><div class="bar"><i id="l5-bar"></i></div><span>5 分钟</span></div>
        <div><div class="big" id="l15">--</div><div class="bar"><i id="l15-bar"></i></div><span>15 分钟</span></div>
      </div>
      <div class="sub" id="load-sub">-</div>
      <canvas id="sp-load" class="spark"></canvas>
    </div>
    <div class="card">
      <h3>CPU</h3>
      <div class="big" id="cpu-now">--</div>
      <div class="bar"><i id="cpu-bar"></i></div>
      <div class="cores" id="cores"></div>
      <canvas id="sp-cpu" class="spark"></canvas>
      <div class="sub" id="cpu-sub">-</div>
    </div>
    <div class="card">
      <h3>内存</h3>
      <div class="big" id="mem-now">--</div>
      <div class="bar membar"><i id="mem-bar"></i></div>
      <div class="sub" id="mem-sub">-</div>
      <div class="swaprow" id="swap-row" style="display:none">
        <span class="arr">Swap</span>
        <div class="bar sm swapbar"><i id="swap-bar"></i></div>
        <span class="sub" id="swap-txt">-</span>
      </div>
      <canvas id="sp-mem" class="spark"></canvas>
    </div>
    <div class="card">
      <h3>网络 (聚合物理网卡)</h3>
      <div class="netrow"><span class="arr">&#8595; 下载</span><b id="rx-now">-</b><span class="arr">&#8593; 上传</span><b id="tx-now" class="up">-</b></div>
      <canvas id="sp-net" class="spark"></canvas>
      <div id="net-tbl"></div>
    </div>
    <div class="card">
      <h3>磁盘</h3>
      <div id="mounts"></div>
      <div class="netrow"><span class="arr">读取</span><b id="dr-now">-</b><span class="arr">写入</span><b id="dw-now" class="up">-</b></div>
      <canvas id="sp-io" class="spark"></canvas>
    </div>
  </section>
  <div class="hist-head">
    <h2>历史趋势</h2>
    <div class="rangeswrap"><div id="ranges" class="ranges"></div><span id="updated"></span></div>
  </div>
  <section id="charts">
    <div class="chartcard"><div class="ch-h"><h4>CPU 使用率 (%)</h4><span id="lg-cpu" class="lgs"></span></div><canvas id="ch-cpu" class="chart"></canvas></div>
    <div class="chartcard"><div class="ch-h"><h4>内存 / Swap 用量</h4><span id="lg-mem" class="lgs"></span></div><canvas id="ch-mem" class="chart"></canvas></div>
    <div class="chartcard"><div class="ch-h"><h4>网络流量速率</h4><span id="lg-net" class="lgs"></span></div><canvas id="ch-net" class="chart"></canvas></div>
    <div class="chartcard"><div class="ch-h"><h4>磁盘 IO 速率</h4><span id="lg-io" class="lgs"></span></div><canvas id="ch-io" class="chart"></canvas></div>
    <div class="chartcard"><div class="ch-h"><h4>根分区使用率 (%)</h4><span id="lg-dsk" class="lgs"></span></div><canvas id="ch-dsk" class="chart"></canvas></div>
  </section>
</main>
<footer id="ver">gotop &middot; 数据存储于本地磁盘, 重启不丢失</footer>
<div id="tt"></div>
<script>
function $(id){return document.getElementById(id);}
var state={range:86400};
var live={cpu:[],mem:[],rx:[],tx:[],dr:[],dw:[],l1:[]};
var charts={},sparks={};

function fmtBytes(v){
  if(v===null||v===undefined||isNaN(v))return '-';
  var u=['B','KB','MB','GB','TB','PB'],i=0;v=Math.max(0,v);
  while(v>=1024&&i<u.length-1){v/=1024;i++;}
  return (i===0?Math.round(v):v.toFixed(v>=100?0:1))+' '+u[i];
}
function fmtRate(v){return fmtBytes(v)+'/s';}
function fmtPct(v){return (v===null||v===undefined||isNaN(v))?'-':v.toFixed(1)+'%';}
function pad2(n){return (n<10?'0':'')+n;}
function fmtDur(s){
  if(!isFinite(s)||s<=0)return '-';
  if(s<60)return Math.round(s)+' 秒';
  var d=Math.floor(s/86400),h=Math.floor(s%86400/3600),m=Math.floor(s%3600/60);
  return (d?d+' 天 ':'')+(d||h?h+' 小时 ':'')+m+' 分钟';
}
// 时间标签: 跨度超过 6 小时带日期(否则 24 小时图的首尾刻度看起来一样); sec 为 true 时带秒
function fmtT(ms,spanSec,sec){
  var d=new Date(ms);
  var hm=pad2(d.getHours())+':'+pad2(d.getMinutes())+(sec?':'+pad2(d.getSeconds()):'');
  if(spanSec>21600)return pad2(d.getMonth()+1)+'-'+pad2(d.getDate())+' '+hm;
  return hm;
}
function niceMax(v){
  if(!isFinite(v)||v<=0)return 1;
  var e=Math.pow(10,Math.floor(Math.log(v)/Math.LN10)),f=v/e;
  var n=f<=1?1:f<=1.5?1.5:f<=2?2:f<=3?3:f<=5?5:f<=7.5?7.5:10;
  return n*e;
}
function rgba(hex,a){
  var r=parseInt(hex.slice(1,3),16),g=parseInt(hex.slice(3,5),16),b=parseInt(hex.slice(5,7),16);
  return 'rgba('+r+','+g+','+b+','+a+')';
}
function api(p){return fetch(p,{cache:'no-store'}).then(function(r){if(!r.ok)throw new Error('HTTP '+r.status);return r.json();});}
function pushLive(arr,ts,v){arr.push([ts,v]);if(arr.length>220)arr.shift();}
function hideTT(){var t=$('tt');if(t)t.style.display='none';}
function showTT(html,cx,cy){
  var t=$('tt');t.innerHTML=html;t.style.display='block';
  var x=cx+14,y=cy+14;
  if(x+t.offsetWidth>window.innerWidth-10)x=cx-t.offsetWidth-12;
  if(y+t.offsetHeight>window.innerHeight-10)y=cy-t.offsetHeight-12;
  t.style.left=x+'px';t.style.top=y+'px';
}

function Chart(cv,opts){
  this.cv=cv;this.ctx=cv.getContext('2d');this.o=opts||{};
  if(!this.o.maxGap)this.o.maxGap=Infinity;
  this.series=[];this.hover=null;
  var s=this;
  cv.addEventListener('mousemove',function(e){s.onmove(e);});
  cv.addEventListener('mouseleave',function(){s.hover=null;hideTT();s.draw();});
  window.addEventListener('resize',function(){s.draw();});
}
Chart.prototype.layout=function(){
  var cv=this.cv,dpr=window.devicePixelRatio||1;
  var w=cv.clientWidth||300,h=cv.clientHeight||80;
  if(cv.width!==Math.round(w*dpr)||cv.height!==Math.round(h*dpr)){cv.width=Math.round(w*dpr);cv.height=Math.round(h*dpr);}
  this.w=w;this.h=h;this.ctx.setTransform(dpr,0,0,dpr,0,0);
  this.L=this.o.mini?6:56;this.R=8;this.T=this.o.mini?3:10;this.B=this.o.mini?3:22;
  this.pw=Math.max(10,this.w-this.L-this.R);this.ph=Math.max(10,this.h-this.T-this.B);
};
Chart.prototype.bounds=function(){
  var x0=Infinity,x1=-Infinity,y1=0,i,j;
  for(i=0;i<this.series.length;i++){var pts=this.series[i].pts;
    for(j=0;j<pts.length;j++){var p=pts[j];
      if(p[0]<x0)x0=p[0];if(p[0]>x1)x1=p[0];if(p[1]>y1)y1=p[1];}}
  // 指定了横轴范围(历史图固定为所选时间范围)则采用, 否则跟随数据范围
  if(this.o.xMin!=null&&this.o.xMax>this.o.xMin){x0=this.o.xMin;x1=this.o.xMax;}
  else if(x0===Infinity){x1=Date.now();x0=x1-3600000;}
  if(x1<=x0)x1=x0+60000;
  this.x0=x0;this.x1=x1;
  this.y1=this.o.yMax?this.o.yMax:niceMax(y1);
  this.y0=0;
};
Chart.prototype.X=function(ts){
  var x=this.L+(ts-this.x0)/(this.x1-this.x0)*this.pw;
  if(x<this.L)x=this.L;if(x>this.L+this.pw)x=this.L+this.pw;
  return x;
};
Chart.prototype.Y=function(v){
  var y=this.T+this.ph-(v-this.y0)/(this.y1-this.y0)*this.ph;
  if(y<this.T)y=this.T;if(y>this.T+this.ph)y=this.T+this.ph;
  return y;
};
// 绘制 pts[a,b) 这一段连续数据的折线路径(不描边)
Chart.prototype.path=function(pts,a,b){
  var c=this.ctx;c.beginPath();
  for(var k=a;k<b;k++){
    var x=this.X(pts[k][0]),y=this.Y(pts[k][1]);
    if(k===a)c.moveTo(x,y);else c.lineTo(x,y);
  }
};
// 填充并描边 pts[a,b) 这一段; 只有一个点时画一个圆点
Chart.prototype.drawRun=function(se,pts,a,b){
  var c=this.ctx;
  if(b-a>1&&this.o.fill!==false){
    this.path(pts,a,b);
    c.lineTo(this.X(pts[b-1][0]),this.T+this.ph);
    c.lineTo(this.X(pts[a][0]),this.T+this.ph);
    c.closePath();c.fillStyle=rgba(se.color,0.10);c.fill();
  }
  if(b-a>1){this.path(pts,a,b);c.strokeStyle=se.color;c.lineWidth=this.o.mini?1.2:1.8;c.lineJoin='round';c.stroke();}
  else{c.beginPath();c.arc(this.X(pts[a][0]),this.Y(pts[a][1]),2.5,0,6.3);c.fillStyle=se.color;c.fill();}
};
Chart.prototype.setData=function(series){this.series=series||[];this.draw();this.renderLegend();};
Chart.prototype.renderLegend=function(){
  if(!this.o.legend)return;
  var el=$(this.o.legend);if(!el)return;
  var h='';
  for(var i=0;i<this.series.length;i++){h+='<span class="lg"><i style="background:'+this.series[i].color+'"></i>'+this.series[i].name+'</span>';}
  el.innerHTML=h;
};
Chart.prototype.totalPts=function(){var n=0;for(var i=0;i<this.series.length;i++)n+=this.series[i].pts.length;return n;};
Chart.prototype.draw=function(){
  this.layout();this.bounds();
  var c=this.ctx;c.clearRect(0,0,this.w,this.h);
  c.font='11px system-ui,sans-serif';c.textBaseline='middle';c.lineWidth=1;
  var yFmt=this.o.yFmt||function(v){return String(Math.round(v));};
  c.strokeStyle='rgba(148,163,184,0.16)';
  for(var i=0;i<=4;i++){
    var v=this.y0+(this.y1-this.y0)*i/4,y=this.Y(v);
    c.beginPath();c.moveTo(this.L,y);c.lineTo(this.L+this.pw,y);c.stroke();
    if(!this.o.mini){c.fillStyle='#7c8ba1';c.textAlign='right';c.fillText(yFmt(v),this.L-7,y);}
  }
  if(!this.o.mini){
    c.textAlign='center';
    // 刻度个数随宽度变化, 避免窄屏下标签重叠
    var span=(this.x1-this.x0)/1000,half=span>21600?34:16;
    var ticks=Math.max(2,Math.min(5,Math.floor(this.pw/(half*2+16))));
    for(var i2=0;i2<ticks;i2++){
      var ts=this.x0+(this.x1-this.x0)*i2/(ticks-1),x=this.X(ts);
      c.fillText(fmtT(ts,span),Math.max(this.L+half,Math.min(this.w-half,x)),this.h-9);
    }
  }
  if(this.totalPts()===0){
    c.fillStyle='#64748b';c.textAlign='center';
    c.fillText('暂无数据',this.L+this.pw/2,this.T+this.ph/2);
    return;
  }
  for(var s=0;s<this.series.length;s++){
    var se=this.series[s],pts=se.pts;
    // 相邻两点间隔超过 maxGap 视为数据缺口(服务停机等): 在缺口处断开,
    // 每一段连续数据各自填充和描边
    for(var a=0,b;a<pts.length;a=b){
      for(b=a+1;b<pts.length&&pts[b][0]-pts[b-1][0]<=this.o.maxGap;b++);
      this.drawRun(se,pts,a,b);
    }
  }
  if(this.hover!==null){
    c.strokeStyle='rgba(148,163,184,0.5)';c.lineWidth=1;
    c.beginPath();c.moveTo(this.hover,this.T);c.lineTo(this.hover,this.T+this.ph);c.stroke();
  }
};
Chart.prototype.onmove=function(e){
  if(!this.series.length||!this.series[0].pts.length)return;
  var rect=this.cv.getBoundingClientRect();
  var mx=e.clientX-rect.left;
  if(mx<this.L||mx>this.L+this.pw){this.hover=null;hideTT();this.draw();return;}
  var ts=this.x0+(mx-this.L)/this.pw*(this.x1-this.x0);
  var span=(this.x1-this.x0)/1000,rows='',snap=ts;
  for(var i=0;i<this.series.length;i++){
    var pts=this.series[i].pts,best=null;
    for(var k=0;k<pts.length;k++){
      if(best===null||Math.abs(pts[k][0]-ts)<Math.abs(best[0]-ts))best=pts[k];
    }
    if(best){
      if(i===0)snap=best[0];
      rows+='<div><i class="tti" style="background:'+this.series[i].color+'"></i>'+this.series[i].name+': <b>'+(this.o.tipFmt?this.o.tipFmt(best[1]):Math.round(best[1]))+'</b></div>';
    }
  }
  this.hover=this.X(snap);this.draw();
  showTT('<div class="ttt">'+fmtT(snap,span,true)+'</div>'+rows,e.clientX,e.clientY);
};

function initCharts(){
  charts.cpu=new Chart($('ch-cpu'),{yMax:100,legend:'lg-cpu',yFmt:function(v){return v.toFixed(0)+'%';},tipFmt:fmtPct});
  charts.mem=new Chart($('ch-mem'),{legend:'lg-mem',yFmt:fmtBytes,tipFmt:fmtBytes});
  charts.net=new Chart($('ch-net'),{legend:'lg-net',yFmt:fmtBytes,tipFmt:fmtRate});
  charts.io=new Chart($('ch-io'),{legend:'lg-io',yFmt:fmtBytes,tipFmt:fmtRate});
  charts.dsk=new Chart($('ch-dsk'),{yMax:100,legend:'lg-dsk',yFmt:function(v){return v.toFixed(0)+'%';},tipFmt:fmtPct});
  sparks.cpu=new Chart($('sp-cpu'),{mini:true,yMax:100});
  sparks.mem=new Chart($('sp-mem'),{mini:true});
  sparks.net=new Chart($('sp-net'),{mini:true});
  sparks.io=new Chart($('sp-io'),{mini:true});
  sparks.load=new Chart($('sp-load'),{mini:true});
}

var RANGES=[[3600,'1小时'],[21600,'6小时'],[86400,'24小时'],[259200,'3天'],[604800,'7天']];
function initRanges(){
  var box=$('ranges');
  RANGES.forEach(function(r){
    var b=document.createElement('button');
    b.textContent=r[1];
    if(r[0]===state.range)b.className='on';
    b.onclick=function(){
      state.range=r[0];
      var btns=box.querySelectorAll('button');
      for(var i=0;i<btns.length;i++)btns[i].className=(btns[i]===b)?'on':'';
      refreshHist();
    };
    box.appendChild(b);
  });
}

function coreBars(cpus){
  if(!cpus||!cpus.length)return '';
  var h='';
  for(var i=0;i<cpus.length;i++){
    var v=Math.max(0,Math.min(100,cpus[i]));
    h+='<div class="core" title="CPU'+i+': '+v.toFixed(1)+'%"><i style="height:'+v+'%"></i></div>';
  }
  return h;
}
function netRows(list){
  if(!list||!list.length)return '';
  var arr=list.slice().sort(function(a,b){return (b.rx+b.tx)-(a.rx+a.tx);});
  var h='<table class="mini-t"><tr><th>网卡</th><th>&#8595;</th><th>&#8593;</th><th>累计&#8595;</th><th>累计&#8593;</th></tr>';
  var n=Math.min(arr.length,8);
  for(var i=0;i<n;i++){var it=arr[i];
    h+='<tr><td>'+it.n+'</td><td>'+fmtRate(it.rx)+'</td><td>'+fmtRate(it.tx)+'</td><td>'+fmtBytes(it.rxt)+'</td><td>'+fmtBytes(it.txt)+'</td></tr>';
  }
  return h+'</table>';
}
function mountRows(list){
  if(!list||!list.length)return '<div class="sub">未获取到挂载点</div>';
  var h='<table class="mini-t"><tr><th>挂载点</th><th>已用 / 总量</th><th style="width:36%">使用率</th></tr>';
  for(var i=0;i<list.length;i++){
    var m=list[i],pct=m.t>0?m.u/m.t*100:0;
    h+='<tr><td title="'+m.d+'" style="max-width:110px;overflow:hidden;text-overflow:ellipsis">'+m.p+'</td>'+
       '<td>'+fmtBytes(m.u)+' / '+fmtBytes(m.t)+'</td>'+
       '<td><div class="bar sm'+(pct>=90?' danger':'')+'"><i style="width:'+Math.min(100,pct)+'%"></i></div></td></tr>';
  }
  return h+'</table>';
}
function esc(s){return String(s).replace(/[&<>"]/g,function(c){return {'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;'}[c];});}
// hwRows 服务器配置卡: CPU / 内存 / 网卡及 IP / 硬盘
function hwRows(h){
  var rows='',cores=h.phys_cores?(h.phys_cores+' 核 / '+h.cores+' 线程'):(h.cores?(h.cores+' 线程'):'');
  if(h.cpu_model)rows+='<tr><th>CPU</th><td colspan="3" title="'+esc(h.cpu_model)+'">'+esc(h.cpu_model)+'</td></tr>';
  if(cores)rows+='<tr><th>'+(h.cpu_model?'':'CPU')+'</th><td colspan="3" class="dim">'+cores+'</td></tr>';
  if(h.mem_total>0)rows+='<tr><th>内存</th><td colspan="3"><span class="v">'+fmtBytes(h.mem_total)+'</span>'+(h.swap_total>0?' <span class="dim">· Swap '+fmtBytes(h.swap_total)+'</span>':'')+'</td></tr>';
  var nics=h.nics||[],disks=h.disks||[],i,j;
  if(!nics.length)rows+='<tr><th>网卡</th><td colspan="3" class="dim">未获取到</td></tr>';
  for(i=0;i<nics.length;i++){
    var n=nics[i],ips=(n.ips&&n.ips.length)?n.ips:[n.up?'无 IP':'未启用'];
    for(j=0;j<ips.length;j++){
      rows+='<tr><th>'+(i===0&&j===0?'网卡':'')+'</th><td title="'+esc(n.n)+'">'+(j===0?esc(n.n):'')+'</td><td colspan="2" class="v" title="'+esc(n.mac||'')+'">'+esc(ips[j])+'</td></tr>';
    }
  }
  if(!disks.length)rows+='<tr><th>硬盘</th><td colspan="3" class="dim">未获取到</td></tr>';
  for(i=0;i<disks.length;i++){
    var d=disks[i];
    rows+='<tr><th>'+(i===0?'硬盘':'')+'</th><td title="'+esc(d.n)+'">'+esc(d.n)+'</td><td title="'+esc(d.model||'')+'">'+esc(d.model||'')+(d.ssd?' <span class="dim">SSD</span>':'')+'</td><td class="sz v">'+fmtBytes(d.size)+'</td></tr>';
  }
  if(!rows)return '<div class="sub">未获取到硬件信息</div>';
  return '<table class="mini-t cfg"><colgroup><col class="c-lb"><col class="c-nm"><col><col class="c-sz"></colgroup>'+rows+'</table>';
}
// setLoad 更新一个负载值, 进度条为相对核数的占比
function setLoad(id,v,cores){
  $(id).textContent=v.toFixed(2);
  var pct=cores>0?Math.min(100,v/cores*100):0,bar=$(id+'-bar');
  bar.style.width=pct+'%';
  bar.parentNode.className='bar'+(pct>=90?' danger':'');
}

function refreshNow(){
  api('/api/now').then(function(S){
    var ts=(S.ts||Math.floor(Date.now()/1000))*1000,cores=S.cpus?S.cpus.length:0;
    $('cpu-now').textContent=fmtPct(S.cpu);
    $('cpu-bar').style.width=Math.max(0,Math.min(100,S.cpu))+'%';
    $('cores').innerHTML=coreBars(S.cpus);
    $('cpu-sub').textContent=cores?(cores+' 核'):'';
    pushLive(live.cpu,ts,S.cpu);
    sparks.cpu.setData([{name:'CPU',color:'#38bdf8',pts:live.cpu}]);

    var mp=S.mt>0?S.mu/S.mt*100:0;
    $('mem-now').textContent=fmtBytes(S.mu);
    $('mem-bar').style.width=Math.min(100,mp)+'%';
    $('mem-sub').textContent='总量 '+fmtBytes(S.mt)+' · 已用 '+fmtPct(mp);
    if(S.st>0){
      $('swap-row').style.display='flex';
      $('swap-bar').style.width=Math.min(100,S.su/S.st*100)+'%';
      $('swap-txt').textContent=fmtBytes(S.su)+' / '+fmtBytes(S.st);
    }else{$('swap-row').style.display='none';}
    sparks.mem.o.yMax=S.mt>0?S.mt:null;
    pushLive(live.mem,ts,S.mu);
    sparks.mem.setData([{name:'内存',color:'#a78bfa',pts:live.mem}]);

    $('rx-now').textContent=fmtRate(S.rx);
    $('tx-now').textContent=fmtRate(S.tx);
    pushLive(live.rx,ts,S.rx);pushLive(live.tx,ts,S.tx);
    sparks.net.setData([{name:'下载',color:'#34d399',pts:live.rx},{name:'上传',color:'#fbbf24',pts:live.tx}]);
    $('net-tbl').innerHTML=netRows(S.net);

    $('mounts').innerHTML=mountRows(S.mounts);
    $('dr-now').textContent=fmtRate(S.dr);
    $('dw-now').textContent=fmtRate(S.dw);
    pushLive(live.dr,ts,S.dr);pushLive(live.dw,ts,S.dw);
    sparks.io.setData([{name:'读',color:'#60a5fa',pts:live.dr},{name:'写',color:'#fb923c',pts:live.dw}]);

    setLoad('l1',S.l1,cores);setLoad('l5',S.l5,cores);setLoad('l15',S.l15,cores);
    $('load-sub').textContent=cores?('按 '+cores+' 核计算 · 1 分钟负载约 '+Math.round(S.l1/cores*100)+'%'):'';
    pushLive(live.l1,ts,S.l1);
    sparks.load.setData([{name:'负载',color:'#38bdf8',pts:live.l1}]);
    $('uptime').textContent='已运行 '+fmtDur(S.up);
    var t=$('tick');t.textContent='更新于 '+new Date(ts).toLocaleTimeString('zh-CN',{hour12:false});t.style.color='#64748b';
  }).catch(function(e){
    var t=$('tick');t.textContent='采集接口异常: '+e;t.style.color='#f87171';
  });
}

function refreshHist(){
  var range=state.range;
  api('/api/history?range='+range+'&max=900').then(function(d){
    var pts=d.points||[];
    var gap=(d.bucket||60)*3000; // 相邻两点间隔超过 3 个采样间隔视为数据缺口(服务停机等), 折线在此断开
    // 横轴固定为所选时间范围(以服务端时间为准): 数据不足的部分留白, 不把现有数据拉伸到整个宽度
    var x1=(d.now||Math.floor(Date.now()/1000))*1000,x0=x1-range*1000;
    var mk=function(key){return pts.map(function(p){return [p.ts*1000,p[key]];});};
    var mkd=function(key){return pts.map(function(p){var dt=p.dt||0;return [p.ts*1000,dt>0?p[key]/dt*100:0];});};
    var set=function(ch,series){ch.o.maxGap=gap;ch.o.xMin=x0;ch.o.xMax=x1;ch.setData(series);};
    set(charts.cpu,[{name:'CPU 使用率',color:'#38bdf8',pts:mk('cpu')}]);
    var mems=[{name:'内存已用',color:'#a78bfa',pts:mk('mu')}];
    if(pts.length&&pts[pts.length-1].st>0)mems.push({name:'Swap 已用',color:'#f472b6',pts:mk('su')});
    set(charts.mem,mems);
    set(charts.net,[{name:'下载',color:'#34d399',pts:mk('rx')},{name:'上传',color:'#fbbf24',pts:mk('tx')}]);
    set(charts.io,[{name:'磁盘读取',color:'#60a5fa',pts:mk('dr')},{name:'磁盘写入',color:'#fb923c',pts:mk('dw')}]);
    set(charts.dsk,[{name:'根分区使用率',color:'#f87171',pts:mkd('du')}]);
    $('updated').textContent=pts.length
      ?('共 '+pts.length+' 个数据点 · 更新于 '+new Date().toLocaleTimeString('zh-CN',{hour12:false}))
      :'暂无历史数据';
  }).catch(function(e){$('updated').textContent='历史数据加载失败: '+e;});
}

function loadHost(){
  api('/api/host').then(function(h){
    var cores=h.phys_cores?(h.phys_cores+' 核'+(h.cores!==h.phys_cores?' '+h.cores+' 线程':'')):(h.cores+' 核');
    $('hostinfo').textContent=h.hostname+' · '+h.os+' · '+h.kernel+' ('+h.arch+') · '+cores;
    document.title=h.hostname+' · gotop 监控';
    $('conf').textContent='采集间隔 '+h.interval+' 秒 · 数据保留 '+h.keep_hours+' 小时';
    $('ver').textContent='gotop v'+h.version+' · 数据存储于本地磁盘, 重启不丢失';
    $('hw').innerHTML=hwRows(h);
  }).catch(function(){
    $('hostinfo').textContent='主机信息加载失败';
    $('hw').innerHTML='<div class="sub">硬件信息加载失败</div>';
  });
}

initCharts();initRanges();loadHost();refreshNow();refreshHist();
setInterval(refreshNow,5000);
setInterval(function(){refreshHist();loadHost();},60000);
</script>
</body>
</html>
`

// ---------- main ----------

func main() {
	var (
		addr     string
		dataDir  string
		interval time.Duration
		bucket   time.Duration
		keep     time.Duration
		user     string
		pass     string
		showVer  bool
	)
	flag.StringVar(&addr, "addr", ":8080", "Web 服务监听地址")
	flag.StringVar(&dataDir, "data", "./gotop-data", "历史数据存储目录")
	flag.DurationVar(&interval, "interval", 5*time.Second, "采集间隔")
	flag.DurationVar(&bucket, "bucket", time.Minute, "历史数据聚合粒度")
	flag.DurationVar(&keep, "keep", 7*24*time.Hour, "历史数据保留时长")
	flag.StringVar(&user, "user", "", "启用 HTTP Basic 认证的用户名(留空则关闭认证)")
	flag.StringVar(&pass, "pass", "", "HTTP Basic 认证密码")
	flag.BoolVar(&showVer, "version", false, "打印版本号后退出")
	flag.Parse()

	if showVer {
		fmt.Println("gotop", version)
		return
	}
	if interval < 500*time.Millisecond {
		interval = 500 * time.Millisecond
	}
	if bucket < interval {
		bucket = interval
	}
	if keep < time.Hour {
		keep = time.Hour
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		log.Fatalf("无法创建数据目录 %s: %v", dataDir, err)
	}

	m := &Monitor{
		dataDir:   dataDir,
		interval:  interval,
		bucket:    bucket,
		keep:      keep,
		rawCap:    int(rawWindow/interval) + 16,
		startTime: time.Now(),
	}
	if m.rawCap < 240 {
		m.rawCap = 240
	}
	m.loadHistory()
	m.collect() // 先采一次建立基线(不入库), 之后每个周期的采样才有速率可算

	guard := makeGuard(user, pass)
	mux := http.NewServeMux()
	mux.HandleFunc("/", guard(handleIndex))
	mux.HandleFunc("/api/now", guard(m.handleNow))
	mux.HandleFunc("/api/host", guard(m.handleHost))
	mux.HandleFunc("/api/history", guard(m.handleHistory))

	srv := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	// 采集循环; stopCollect 关闭后, 等当前这次采集结束即退出
	stopCollect := make(chan struct{})
	collected := make(chan struct{})
	go func() {
		defer close(collected)
		tk := time.NewTicker(interval)
		defer tk.Stop()
		for {
			select {
			case <-tk.C:
				m.collect()
			case <-stopCollect:
				return
			}
		}
	}()

	// 每小时清理过期数据文件
	go func() {
		tk := time.NewTicker(time.Hour)
		defer tk.Stop()
		for range tk.C {
			m.cleanupOldFiles()
		}
	}()

	// 优雅退出: 先停采集(避免与保存并发), 再停 HTTP, 最后把未满一个聚合桶的数据落盘.
	// main 要等 shutdownDone: Shutdown 一返回 ListenAndServe 就会结束, 必须等保存完成进程才能退出
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
		s := <-sig
		log.Printf("收到 %v 信号, 正在保存数据并退出...", s)
		close(stopCollect)
		<-collected
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		m.flushPending()
	}()

	showAddr := addr
	if strings.HasPrefix(addr, ":") {
		showAddr = "127.0.0.1" + addr
	}
	log.Printf("gotop %s 已启动: http://%s  (数据目录: %s, 采集间隔: %s, 历史保留: %s)",
		version, showAddr, dataDir, interval, keep)
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("HTTP 服务异常退出: %v", err)
		}
	}()
	<-shutdownDone
	log.Println("gotop 已退出")
}
