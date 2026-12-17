package fetch

import (
	"crypto/rand"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
)

type Manager struct {
	InterfaceName string
	Prefix        netip.Prefix

	gwOnce sync.Once
	gw     netip.Addr
	gwErr  error
}

// NewManager 初始化管理器，例如 prefixStr 为 "2001:470:c:6c::/64"
func NewManager(iface string, prefixStr string) (*Manager, error) {
	if prefixStr == "" {
		prefixStr = os.Getenv("IPV6_PREFIX")
		if prefixStr == "" {
			prefixStr = "2001:470:c:6c::/64" // 默认值
		}
	}
	if iface == "" {
		iface = "sit1" // 默认值
	}

	prefix, err := netip.ParsePrefix(prefixStr)
	if err != nil {
		return nil, fmt.Errorf("invalid prefix: %w", err)
	}

	return &Manager{
		InterfaceName: iface,
		Prefix:        prefix,
	}, nil
}

// GenerateIP 生成该前缀下的一个合法随机 IPv6 地址
func (m *Manager) GenerateIP() (netip.Addr, error) {
	prefixBytes := m.Prefix.Addr().As16()
	maskBits := m.Prefix.Bits()

	// 获取随机后缀字节数 (128 - maskBits) / 8
	randomBytesNeeded := (128 - maskBits) / 8
	randomPart := make([]byte, randomBytesNeeded)
	if _, err := rand.Read(randomPart); err != nil {
		return netip.Addr{}, err
	}

	// 组合前缀和随机部分
	// 注意：这里简单处理 64 位前缀的情况，如果前缀不是 8 的倍数需要位运算
	newIPBytes := prefixBytes
	for i := 0; i < randomBytesNeeded; i++ {
		newIPBytes[15-i] = randomPart[len(randomPart)-1-i]
	}

	return netip.AddrFrom16(newIPBytes), nil
}

// AddAddr 在网卡上添加 IP
func (m *Manager) AddAddr(ip netip.Addr) error {
	// 格式: ip addr add 2001:db8::1/64 dev sit1
	fullAddr := fmt.Sprintf("%s/%d", ip.String(), m.Prefix.Bits())
	cmd := exec.Command("/usr/sbin/ip", "addr", "add", fullAddr, "dev", m.InterfaceName)
	if output, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("failed to add ip %s: %s, %w", fullAddr, string(output), err)
	}
	return nil
}

// DelAddr 在网卡上移除 IP
func (m *Manager) DelAddr(ip netip.Addr) error {
	fullAddr := fmt.Sprintf("%s/%d", ip.String(), m.Prefix.Bits())
	cmd := exec.Command("/usr/sbin/ip", "addr", "del", fullAddr, "dev", m.InterfaceName)
	if output, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("failed to del ip %s: %s, %w", fullAddr, string(output), err)
	}
	return nil
}

var reDefaultGateway = regexp.MustCompile(`via\s+([0-9a-fA-F:]+)`)

// Gateway 返回默认 IPv6 网关地址（解析 ip -6 route show default）。
func (m *Manager) Gateway() (netip.Addr, error) {
	m.gwOnce.Do(func() {
		out, err := exec.Command("/usr/sbin/ip", "-6", "route", "show", "default", "dev", m.InterfaceName).Output()
		if err != nil {
			out, err = exec.Command("/usr/sbin/ip", "-6", "route", "show", "default").Output()
		}
		if err != nil {
			m.gwErr = fmt.Errorf("read default route: %w", err)
			return
		}
		matches := reDefaultGateway.FindSubmatch(out)
		if len(matches) < 2 {
			m.gwErr = fmt.Errorf("no default IPv6 gateway in %q", strings.TrimSpace(string(out)))
			return
		}
		addr, err := netip.ParseAddr(string(matches[1]))
		if err != nil {
			m.gwErr = fmt.Errorf("parse gateway %q: %w", string(matches[1]), err)
			return
		}
		m.gw = addr
	})
	return m.gw, m.gwErr
}

// Warmup 用指定源地址向默认网关发一个 ICMP echo，预热邻居表。
// 新添加的 IPv6 地址首次出包可能因邻居表未建立而丢包，先 ping 一下网关即可。
func (m *Manager) Warmup(ip netip.Addr) error {
	gw, err := m.Gateway()
	if err != nil {
		return err
	}
	pingBin := "/usr/bin/ping"
	if _, statErr := os.Stat(pingBin); statErr != nil {
		if p, lookErr := exec.LookPath("ping"); lookErr == nil {
			pingBin = p
		}
	}
	out, err := exec.Command(pingBin, "-6", "-c", "1", "-W", "2", "-I", ip.String(), gw.String()).CombinedOutput()
	if err != nil {
		return fmt.Errorf("warmup ping %s -> gw %s failed: %s: %w", ip, gw, strings.TrimSpace(string(out)), err)
	}
	return nil
}

// WarmupRetry 对同一源地址最多尝试 attempts 次预热，全部失败返回最后一次错误。
func (m *Manager) WarmupRetry(ip netip.Addr, attempts int) error {
	if attempts <= 0 {
		attempts = 1
	}
	var err error
	for i := 0; i < attempts; i++ {
		if err = m.Warmup(ip); err == nil {
			return nil
		}
	}
	return err
}
