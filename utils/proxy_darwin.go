//go:build darwin
// +build darwin

// nolint: errcheck
package utils

import (
	"context"
	"errors"
	"fmt"
	"net"
	"time"

	"os/exec"
	"strings"
	"sync"
)

// GetProxyBypassList 获取代理绕过列表
func GetProxyBypassList() []string {
	// 基础绕过列表（本地和内网）
	// 注意：分流功能已在 Go 程序中实现，系统代理设置为全局代理
	// Go 程序会根据分流模式自动决定哪些流量走代理，哪些直连
	baseBypass := []string{
		"localhost", "127.*", "10.*", "172.16.*", "172.17.*", "172.18.*",
		"172.19.*", "172.20.*", "172.21.*", "172.22.*", "172.23.*", "172.24.*",
		"172.25.*", "172.26.*", "172.27.*", "172.28.*", "172.29.*", "172.30.*",
		"172.31.*", "192.168.*", "*.local", "169.254.*",
	}
	return baseBypass
}

type ProxyState struct {
	Enabled    bool
	Host, Port string
	BypassList []string
}

var stateMutex sync.Mutex
var originalState map[string]ProxyState

var networkSetup = func(args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "networksetup", args...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("networksetup %s: %w (%s)", args[0], err, out)
	}
	return strings.TrimSpace(string(out)), nil
}

func SaveProxyState() error {
	stateMutex.Lock()
	defer stateMutex.Unlock()
	listing, err := networkSetup("-listallnetworkservices")
	if err != nil {
		return err
	}
	states := make(map[string]ProxyState)
	for i, line := range strings.Split(listing, "\n") {
		service := strings.TrimSpace(line)
		if i == 0 || service == "" || strings.HasPrefix(service, "*") {
			continue
		}
		raw, err := networkSetup("-getsocksfirewallproxy", service)
		if err != nil {
			return err
		}
		var state ProxyState
		known := false
		for _, field := range strings.Split(raw, "\n") {
			k, v, _ := strings.Cut(field, ":")
			v = strings.TrimSpace(v)
			switch k {
			case "Enabled":
				known = v == "Yes" || v == "No"
				state.Enabled = v == "Yes"
			case "Server":
				state.Host = v
			case "Port":
				state.Port = v
			}
		}
		if !known || state.Enabled && (state.Host == "" || state.Port == "") {
			return fmt.Errorf("无法读取 %s 的 SOCKS 设置", service)
		}
		bypass, err := networkSetup("-getproxybypassdomains", service)
		if err != nil {
			return err
		}
		if bypass != "" && !strings.HasPrefix(bypass, "There aren't any") {
			state.BypassList = strings.Split(bypass, "\n")
		}
		states[service] = state
	}
	if len(states) == 0 {
		return errors.New("未找到网络服务")
	}
	originalState = states
	return nil
}

func applyProxy(service string, state ProxyState) error {
	var err error
	if state.Host != "" && state.Port != "" {
		_, err = networkSetup("-setsocksfirewallproxy", service, state.Host, state.Port)
	}
	domains := state.BypassList
	if len(domains) == 0 {
		domains = []string{"Empty"}
	}
	_, bypassErr := networkSetup(append([]string{"-setproxybypassdomains", service}, domains...)...)
	enabled := "off"
	if state.Enabled {
		enabled = "on"
	}
	_, enableErr := networkSetup("-setsocksfirewallproxystate", service, enabled)
	return errors.Join(err, bypassErr, enableErr)
}

func SetSystemProxy(enabled bool, listenAddr, routingMode string) error {
	stateMutex.Lock()
	defer stateMutex.Unlock()
	host, port, err := net.SplitHostPort(listenAddr)
	if err != nil {
		return err
	}
	if host == "" || host == "0.0.0.0" {
		host = "127.0.0.1"
	}
	if host == "::" {
		host = "::1"
	}
	if len(originalState) == 0 {
		return errors.New("未保存代理状态")
	}
	for service := range originalState {
		if err := applyProxy(service, ProxyState{enabled, host, port, GetProxyBypassList()}); err != nil {
			return err
		}
	}
	return nil
}

func RestoreProxyState() error {
	stateMutex.Lock()
	defer stateMutex.Unlock()
	var result error
	for service, state := range originalState {
		if err := applyProxy(service, state); err != nil {
			result = errors.Join(result, err)
		} else {
			delete(originalState, service)
		}
	}
	return result
}
