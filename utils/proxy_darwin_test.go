package utils

import (
	"strings"
	"testing"
)

func TestRestorePerService(t *testing.T) {
	old := networkSetup
	defer func() { networkSetup = old; originalState = nil }()
	var calls []string
	networkSetup = func(a ...string) (string, error) {
		switch a[0] {
		case "-listallnetworkservices":
			return "header\nWi-Fi\nLAN\n*disabled", nil
		case "-getsocksfirewallproxy":
			if a[1] == "LAN" {
				return "Enabled: No\nServer: \nPort: 0", nil
			}
			return "Enabled: Yes\nServer: localhost\nPort: 8888", nil
		case "-getproxybypassdomains":
			if a[1] == "LAN" {
				return "There aren't any bypass domains set on LAN.", nil
			}
			return "internal\nlocal", nil
		}
		calls = append(calls, strings.Join(a, " "))
		return "", nil
	}
	if err := SaveProxyState(); err != nil {
		t.Fatal(err)
	}
	if err := SetSystemProxy(true, "0.0.0.0:30000", "global"); err != nil {
		t.Fatal(err)
	}
	calls = nil
	if err := RestoreProxyState(); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"-setsocksfirewallproxy Wi-Fi localhost 8888", "-setproxybypassdomains Wi-Fi internal local", "-setproxybypassdomains LAN Empty", "-setsocksfirewallproxystate LAN off", "-setsocksfirewallproxystate Wi-Fi on"} {
		if !strings.Contains(strings.Join(calls, "\n"), want) {
			t.Fatal(calls)
		}
	}
}
