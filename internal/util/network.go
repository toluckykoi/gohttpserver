package util

import (
	"net"
	"time"
)

// isUsableUnicastAddress 判断地址是否代表已就绪的普通网络接口地址：
// 排除 loopback、未指定地址、链路本地（169.254/fe80，通常是 DHCP 未完成时的 APIPA）
// 与组播地址。任一普通接口拿到此类地址即认为系统网络栈已经完成地址配置。
func isUsableUnicastAddress(ip net.IP) bool {
	if ip == nil || ip.IsUnspecified() || ip.IsLoopback() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsMulticast() {
		return false
	}
	return true
}

// NetworkReady 报告系统是否至少有一个已启用且配置了可用单播地址的非回环接口。
// 用于开机自启时等待 DHCP/静态地址/网卡驱动就绪，避免在只有 APIPA 地址时启动。
func NetworkReady() bool {
	ifaces, err := net.Interfaces()
	if err != nil {
		return false
	}
	for i := range ifaces {
		iface := &ifaces[i]
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			var ip net.IP
			switch a := addr.(type) {
			case *net.IPNet:
				ip = a.IP
			case *net.IPAddr:
				ip = a.IP
			}
			if isUsableUnicastAddress(ip) {
				return true
			}
		}
	}
	return false
}

// WaitForNetwork 轮询 NetworkReady 直到就绪或超时；timeout<=0 时只检查一次。
func WaitForNetwork(timeout time.Duration) bool {
	return waitForNetwork(timeout, NetworkReady)
}

func waitForNetwork(timeout time.Duration, ready func() bool) bool {
	if ready() {
		return true
	}
	if timeout <= 0 {
		return false
	}
	deadline := time.Now().Add(timeout)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return false
		}
		if remaining > time.Second {
			remaining = time.Second
		}
		time.Sleep(remaining)
		if ready() {
			return true
		}
	}
}
