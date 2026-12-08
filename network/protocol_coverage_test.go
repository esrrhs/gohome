package network

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// benchImpairment is how BenchmarkReliableThroughput (and the shared
// runFixedPayloadDownloadWithSpec helper) injects delay/loss/rate.
type benchImpairment string

const (
	benchImpairNone     benchImpairment = ""
	benchImpairUDPProxy benchImpairment = "udp-proxy"
	benchImpairTCTCP    benchImpairment = "tc-tcp"
	benchImpairTCICMP   benchImpairment = "tc-icmp"
)

// protocolCoverage is one row of the Conn protocol coverage matrix.
// protocolCoverageMatrix is the source of truth: TestProtocolCoverageMatrix
// fails if SupportProtos(), protocols.yml, test-portable.py, or bench
// registration drift from this table.
type protocolCoverage struct {
	Name string
	// Reliable matches SupportReliableProtos().
	Reliable bool

	// ProtocolsSelector is the exact -run regex in protocols.yml.
	ProtocolsSelector string
	// PrivilegedLinuxAMD64 means raw sockets; the protocols.yml job is
	// privileged and the protocol is omitted from test-portable.py.
	PrivilegedLinuxAMD64 bool
	// Portable means the protocol has an ENTRIES row in test-portable.py.
	Portable bool
	// PortableSelector defaults to ProtocolsSelector when empty.
	PortableSelector string

	// WANBench means the protocol is a subtest of BenchmarkReliableThroughput
	// (60s WAN download, 200ms one-way delay, 0/10/50% loss).
	WANBench bool
	// Impairment is the link-shaping path used by runFixedPayloadDownloadWithSpec.
	// Required when WANBench is true. Also set for protocols the bandwidth
	// saturation test drives through the same helper (e.g. tcp).
	Impairment benchImpairment
	// AllowUserspaceTCPRateProxy is only meaningful with Impairment tc-tcp:
	// a userspace kernel-TCP byte proxy may sit on the path for rate-only
	// cases. Raw IPPROTO_TCP (faketcp) must not use that proxy.
	AllowUserspaceTCPRateProxy bool
	// WANSkipReason is required for every reliable protocol with WANBench
	// false, and for the unreliable datagram protocol. It is the reason the
	// protocol is registered in the matrix but not in the 60s WAN comparison.
	WANSkipReason string
	// FocusedBench is a BenchmarkXxx name that must exist in this package
	// when the protocol is reliable, not in the WAN bench, and still needs
	// a measurable throughput hook so it cannot silently disappear.
	FocusedBench string
}

// protocolCoverageMatrix lists every NewConn / SupportProtos protocol.
// Adding a protocol to NewConn without a row here fails TestProtocolCoverageMatrix.
var protocolCoverageMatrix = []protocolCoverage{
	{
		Name:              "tcp",
		Reliable:          true,
		ProtocolsSelector: `^TestTcpListenCloseJoinEcho$`,
		Portable:          true,
		// Kernel TCP is already wired for tc-tcp / userspace rate proxy
		// (bandwidth saturation), but it is the baseline transport and was
		// deliberately left out of the 2026-09-19 WAN comparison table.
		Impairment:                 benchImpairTCTCP,
		AllowUserspaceTCPRateProxy: true,
		WANSkipReason:              "kernel TCP is the baseline transport, not a userspace reliable overlay; omitted from the 2026-09-19 WAN comparison",
	},
	{
		Name:              "udp",
		Reliable:          false,
		ProtocolsSelector: `^TestUdpCloseJoinEcho$`,
		Portable:          true,
		WANSkipReason:     "unreliable datagram; not a reliable download protocol",
	},
	{
		Name:              "rudp",
		Reliable:          true,
		ProtocolsSelector: `^TestRudpAcceptImmediateReadWrite$`,
		Portable:          true,
		WANBench:          true,
		Impairment:        benchImpairUDPProxy,
	},
	{
		Name:              "kcp",
		Reliable:          true,
		ProtocolsSelector: `^TestKcp(AcceptImmediateReadWrite|FecLoopback)$`,
		Portable:          true,
		WANBench:          true,
		Impairment:        benchImpairUDPProxy,
	},
	{
		Name:              "quic",
		Reliable:          true,
		ProtocolsSelector: `^TestQuicAcceptImmediateReadWrite$`,
		Portable:          true,
		WANBench:          true,
		Impairment:        benchImpairUDPProxy,
	},
	{
		Name:                       "rhttp",
		Reliable:                   true,
		ProtocolsSelector:          `^TestRhttpH(1|2C)ReusesConnection$`,
		Portable:                   true,
		WANBench:                   true,
		Impairment:                 benchImpairTCTCP,
		AllowUserspaceTCPRateProxy: true,
	},
	{
		Name:              "wss",
		Reliable:          true,
		ProtocolsSelector: `^TestWss`,
		Portable:          true,
		// WSS is a TLS WebSocket stream over kernel TCP, so tc-tcp could
		// shape it, but Listen requires a certificate fixture the generic
		// WAN harness does not install, and it was not in the 2026-09-19 table.
		Impairment:                 benchImpairTCTCP,
		AllowUserspaceTCPRateProxy: true,
		WANSkipReason:              "TLS WebSocket requires a certificate fixture the generic WAN harness does not install; not in the 2026-09-19 WAN comparison",
		FocusedBench:               "BenchmarkWssLoopbackThroughput",
	},
	{
		Name:              "rdns",
		Reliable:          true,
		ProtocolsSelector: `^TestRdns`,
		Portable:          true,
		WANSkipReason:     "DNS tunnel (tiny CutSize, request/response polling) is not a fair WAN bulk-download comparison against rudp/kcp-style transports",
		FocusedBench:      "BenchmarkRdnsLoopbackThroughput",
	},
	{
		Name:                 "ricmp",
		Reliable:             true,
		ProtocolsSelector:    `^TestRicmp(AcceptImmediateReadWrite|AcceptImmediateReadWriteIPv6|DgramClientIPv4)$`,
		PrivilegedLinuxAMD64: true,
		WANBench:             true,
		Impairment:           benchImpairTCICMP,
	},
	{
		Name:                 "faketcp",
		Reliable:             true,
		ProtocolsSelector:    `^TestFaketcp(AcceptImmediateReadWrite|AcceptImmediateReadWriteIPv6|RejectForeignPacket|ReliableLargeEcho|KeyObfuscationEcho|AcceptUnblocksOnClose|ConnectTimeout)$`,
		PrivilegedLinuxAMD64: true,
		WANBench:             true,
		// Raw IPPROTO_TCP packets have real TCP ports, so kernel tc u32
		// sport/dport filters apply. A userspace kernel-TCP proxy cannot
		// sit on the path — that would be a real TCP socket, not fake TCP.
		Impairment:                 benchImpairTCTCP,
		AllowUserspaceTCPRateProxy: false,
	},
}

func protocolCoverageByName() map[string]protocolCoverage {
	out := make(map[string]protocolCoverage, len(protocolCoverageMatrix))
	for _, row := range protocolCoverageMatrix {
		out[row.Name] = row
	}
	return out
}

func wanThroughputProtocols() []string {
	var out []string
	for _, row := range protocolCoverageMatrix {
		if row.WANBench {
			out = append(out, row.Name)
		}
	}
	return out
}

func protocolBenchPath(proto string) (impairment benchImpairment, allowTCPProxy bool, ok bool) {
	row, found := protocolCoverageByName()[proto]
	if !found {
		return benchImpairNone, false, false
	}
	return row.Impairment, row.AllowUserspaceTCPRateProxy, true
}

func TestProtocolCoverageMatrix(t *testing.T) {
	t.Run("matchesSupportProtos", testCoverageMatchesSupportProtos)
	t.Run("rowInvariants", testCoverageRowInvariants)
	t.Run("protocolsYML", testCoverageProtocolsYML)
	t.Run("testPortablePY", testCoverageTestPortablePY)
	t.Run("focusedBenchesExist", testCoverageFocusedBenchesExist)
	t.Run("benchPaths", testCoverageBenchPaths)
}

func testCoverageMatchesSupportProtos(t *testing.T) {
	t.Helper()
	want := append([]string(nil), SupportProtos()...)
	sort.Strings(want)

	got := make([]string, 0, len(protocolCoverageMatrix))
	seen := map[string]bool{}
	for _, row := range protocolCoverageMatrix {
		if row.Name == "" {
			t.Fatal("matrix row with empty Name")
		}
		if seen[row.Name] {
			t.Fatalf("duplicate matrix row %q", row.Name)
		}
		seen[row.Name] = true
		got = append(got, row.Name)
	}
	sort.Strings(got)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("protocolCoverageMatrix=%v, SupportProtos()=%v", got, want)
	}

	reliableWant := map[string]bool{}
	for _, p := range SupportReliableProtos() {
		reliableWant[p] = true
	}
	for _, row := range protocolCoverageMatrix {
		if row.Reliable != reliableWant[row.Name] {
			t.Errorf("%s: Reliable=%v, HasReliableProto=%v", row.Name, row.Reliable, reliableWant[row.Name])
		}
	}
	if len(reliableWant) != func() int {
		n := 0
		for _, row := range protocolCoverageMatrix {
			if row.Reliable {
				n++
			}
		}
		return n
	}() {
		t.Fatalf("reliable count mismatch: SupportReliableProtos=%d matrix=%v", len(reliableWant), wanThroughputProtocols())
	}
}

func testCoverageRowInvariants(t *testing.T) {
	t.Helper()
	for _, row := range protocolCoverageMatrix {
		if row.ProtocolsSelector == "" {
			t.Errorf("%s: empty ProtocolsSelector", row.Name)
		}
		if row.PrivilegedLinuxAMD64 && row.Portable {
			t.Errorf("%s: privileged raw protocols must not be in the portable gate", row.Name)
		}
		if !row.PrivilegedLinuxAMD64 && !row.Portable && row.Name != "" {
			t.Errorf("%s: unprivileged protocol must be Portable (or marked privileged)", row.Name)
		}
		if row.WANBench {
			if row.Impairment == benchImpairNone {
				t.Errorf("%s: WANBench requires an Impairment path", row.Name)
			}
			if row.WANSkipReason != "" {
				t.Errorf("%s: WANBench protocols must not set WANSkipReason", row.Name)
			}
			if !row.Reliable {
				t.Errorf("%s: WANBench requires a reliable protocol", row.Name)
			}
		} else if row.Reliable || row.Name == "udp" {
			if strings.TrimSpace(row.WANSkipReason) == "" {
				t.Errorf("%s: not in WAN bench; WANSkipReason is required so the omission cannot silently disappear", row.Name)
			}
		}
		if row.FocusedBench != "" && !strings.HasPrefix(row.FocusedBench, "Benchmark") {
			t.Errorf("%s: FocusedBench %q must be a BenchmarkXxx name", row.Name, row.FocusedBench)
		}
		if row.Reliable && !row.WANBench && row.FocusedBench == "" && row.Name != "tcp" {
			// tcp is the kernel baseline and is already exercised by
			// TestReliableBandwidthSaturation; other reliable omissions
			// need an explicit focused bench.
			t.Errorf("%s: reliable protocol omitted from WAN bench needs FocusedBench or a documented exception", row.Name)
		}
		if row.Impairment == benchImpairTCTCP && row.Name == "faketcp" && row.AllowUserspaceTCPRateProxy {
			t.Errorf("faketcp must not allow a userspace kernel-TCP rate proxy")
		}
		if row.Impairment == benchImpairUDPProxy && row.Name == "faketcp" {
			t.Errorf("faketcp must not use the UDP netem proxy")
		}
	}
}

func testCoverageProtocolsYML(t *testing.T) {
	t.Helper()
	root := repoRoot(t)
	body, err := os.ReadFile(filepath.Join(root, ".github", "workflows", "protocols.yml"))
	if err != nil {
		t.Fatal(err)
	}
	yml := parseProtocolsYML(t, string(body))
	if len(yml) != len(protocolCoverageMatrix) {
		t.Errorf("protocols.yml has %d protocol entries, matrix has %d", len(yml), len(protocolCoverageMatrix))
	}
	for _, row := range protocolCoverageMatrix {
		got, ok := yml[row.Name]
		if !ok {
			t.Errorf("protocols.yml missing protocol %q", row.Name)
			continue
		}
		if got != row.ProtocolsSelector {
			t.Errorf("protocols.yml selector for %s=%q, matrix=%q", row.Name, got, row.ProtocolsSelector)
		}
	}
	for name := range yml {
		if _, ok := protocolCoverageByName()[name]; !ok {
			t.Errorf("protocols.yml has unknown protocol %q not in protocolCoverageMatrix / SupportProtos()", name)
		}
	}
}

func testCoverageTestPortablePY(t *testing.T) {
	t.Helper()
	root := repoRoot(t)
	body, err := os.ReadFile(filepath.Join(root, "scripts", "test-portable.py"))
	if err != nil {
		t.Fatal(err)
	}
	entries := parsePortableEntries(t, string(body))

	if sel, ok := entries["protocol-coverage"]; !ok || sel != "^TestProtocolCoverage" {
		t.Errorf("test-portable.py must contain protocol-coverage / ^TestProtocolCoverage, got %q ok=%v", sel, ok)
	}

	for _, row := range protocolCoverageMatrix {
		sel, ok := entries[row.Name]
		if row.PrivilegedLinuxAMD64 {
			if ok {
				t.Errorf("test-portable.py must not include privileged protocol %q", row.Name)
			}
			continue
		}
		if !row.Portable {
			continue
		}
		want := row.PortableSelector
		if want == "" {
			want = row.ProtocolsSelector
		}
		if !ok {
			t.Errorf("test-portable.py missing portable protocol %q", row.Name)
			continue
		}
		if sel != want {
			t.Errorf("test-portable.py selector for %s=%q, want %q", row.Name, sel, want)
		}
	}
	for name := range entries {
		if name == "protocol-coverage" {
			continue
		}
		// Non-network package entries (list, lru, ...) are not protocols.
		if _, isProto := protocolCoverageByName()[name]; !isProto {
			continue
		}
		row := protocolCoverageByName()[name]
		if row.PrivilegedLinuxAMD64 {
			t.Errorf("test-portable.py includes privileged protocol %q", name)
		}
	}
}

func testCoverageFocusedBenchesExist(t *testing.T) {
	t.Helper()
	benches := packageBenchmarkNames(t)
	for _, row := range protocolCoverageMatrix {
		if row.FocusedBench == "" {
			continue
		}
		if !benches[row.FocusedBench] {
			t.Errorf("%s: FocusedBench %q is not defined in package network", row.Name, row.FocusedBench)
		}
	}
}

func testCoverageBenchPaths(t *testing.T) {
	t.Helper()
	imp, allow, ok := protocolBenchPath("faketcp")
	if !ok || imp != benchImpairTCTCP || allow {
		t.Fatalf("faketcp path=%q allowTCPProxy=%v ok=%v, want tc-tcp and no userspace TCP proxy", imp, allow, ok)
	}
	imp, _, ok = protocolBenchPath("rdns")
	if !ok || imp != benchImpairNone {
		t.Fatalf("rdns path=%q ok=%v, want none (must not fall through to udp-proxy)", imp, ok)
	}
	imp, allow, ok = protocolBenchPath("rhttp")
	if !ok || imp != benchImpairTCTCP || !allow {
		t.Fatalf("rhttp path=%q allowTCPProxy=%v ok=%v, want tc-tcp with userspace TCP proxy", imp, allow, ok)
	}
	imp, _, ok = protocolBenchPath("rudp")
	if !ok || imp != benchImpairUDPProxy {
		t.Fatalf("rudp path=%q ok=%v, want udp-proxy", imp, ok)
	}
	imp, _, ok = protocolBenchPath("ricmp")
	if !ok || imp != benchImpairTCICMP {
		t.Fatalf("ricmp path=%q ok=%v, want tc-icmp", imp, ok)
	}
	if _, _, ok := protocolBenchPath("not-a-proto"); ok {
		t.Fatal("unknown proto should not be ok")
	}

	wantWAN := wanThroughputProtocols()
	if len(wantWAN) == 0 {
		t.Fatal("WAN bench protocol list is empty")
	}
	// Order is matrix order; BenchmarkReliableThroughput must use this list.
	if got := strings.Join(wantWAN, ","); !strings.Contains(got, "faketcp") || !strings.Contains(got, "rudp") {
		t.Fatalf("unexpected WAN list: %v", wantWAN)
	}
}

func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			if _, err := os.Stat(filepath.Join(dir, ".github", "workflows", "protocols.yml")); err == nil {
				return dir
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("cannot find repository root (go.mod + .github/workflows/protocols.yml)")
		}
		dir = parent
	}
}

var protocolsYMLRe = regexp.MustCompile(`(?m)^[ \t]+- protocol: ([a-z0-9]+)\n[ \t]+selector: '([^']*)'`)

func TestParseProtocolsYMLAcceptsCRLF(t *testing.T) {
	root := repoRoot(t)
	body, err := os.ReadFile(filepath.Join(root, ".github", "workflows", "protocols.yml"))
	if err != nil {
		t.Fatal(err)
	}
	lf := parseProtocolsYML(t, string(body))
	normalized := strings.ReplaceAll(string(body), "\r\n", "\n")
	crlfBody := strings.ReplaceAll(normalized, "\n", "\r\n")
	crlf := parseProtocolsYML(t, crlfBody)
	if len(lf) != len(protocolCoverageMatrix) || len(crlf) != len(lf) {
		t.Fatalf("lf=%d crlf=%d matrix=%d", len(lf), len(crlf), len(protocolCoverageMatrix))
	}
	for name, sel := range lf {
		if crlf[name] != sel {
			t.Errorf("%s: lf=%q crlf=%q", name, sel, crlf[name])
		}
	}
}

func parseProtocolsYML(t *testing.T, body string) map[string]string {
	t.Helper()
	body = strings.ReplaceAll(body, "\r\n", "\n")
	out := make(map[string]string)
	matches := protocolsYMLRe.FindAllStringSubmatch(body, -1)
	if len(matches) == 0 {
		t.Fatal("no protocol/selector pairs parsed from protocols.yml")
	}
	for _, m := range matches {
		name, sel := m[1], m[2]
		if _, dup := out[name]; dup {
			t.Fatalf("duplicate protocols.yml protocol %q", name)
		}
		out[name] = sel
	}
	return out
}

var portableEntryRe = regexp.MustCompile(`\("([a-z0-9-]+)",\s*\[([^\]]*)\],\s*"([^"]*)"\)`)

func parsePortableEntries(t *testing.T, body string) map[string]string {
	t.Helper()
	out := make(map[string]string)
	matches := portableEntryRe.FindAllStringSubmatch(body, -1)
	if len(matches) == 0 {
		t.Fatal("no ENTRIES parsed from test-portable.py")
	}
	for _, m := range matches {
		name, pkgs, sel := m[1], m[2], m[3]
		if !strings.Contains(pkgs, "./network") {
			continue
		}
		if _, dup := out[name]; dup {
			t.Fatalf("duplicate test-portable.py network entry %q", name)
		}
		out[name] = sel
	}
	if len(out) == 0 {
		t.Fatal("no ./network entries parsed from test-portable.py")
	}
	return out
}

func packageBenchmarkNames(t *testing.T) map[string]bool {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	// go test runs with cwd = package directory.
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, dir, func(info os.FileInfo) bool {
		return strings.HasSuffix(info.Name(), "_test.go")
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for _, pkg := range pkgs {
		for _, f := range pkg.Files {
			for _, decl := range f.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Name == nil {
					continue
				}
				if strings.HasPrefix(fn.Name.Name, "Benchmark") {
					out[fn.Name.Name] = true
				}
			}
		}
	}
	return out
}
