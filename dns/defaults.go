package dns

// DefaultDomesticDNS 默认境内直连 DNS 列表 (UDP 及 DoH)
var DefaultDomesticDNS = []string{
	"223.5.5.5:53",
	"119.29.29.29:53",
	"180.184.1.1:53",
}

// DefaultRemoteDoH 默认境外加密安全 DNS (DoH)
var DefaultRemoteDoH = []string{
	"https://1.1.1.1/dns-query",
	"https://8.8.8.8/dns-query",
}

// DefaultReservedCIDRs RFC 标准局域网、回环、链路本地、CGNAT 与组播/保留地址。
// 这些网段均非公网单播目的地，分流时一律直连（经 SPP 也无法到达）。
var DefaultReservedCIDRs = []string{
	"10.0.0.0/8",
	"172.16.0.0/12",
	"192.168.0.0/16",
	"127.0.0.0/8",
	"169.254.0.0/16",
	"100.64.0.0/10", // CGNAT
	"224.0.0.0/4",   // 组播
	"240.0.0.0/4",   // 保留（含 255.255.255.255 广播）
	"::/128",        // 未指定地址
	"::1/128",       // 回环
	"fc00::/7",      // 唯一本地地址
	"fe80::/10",     // 链路本地
	"ff00::/8",      // IPv6 组播
}
