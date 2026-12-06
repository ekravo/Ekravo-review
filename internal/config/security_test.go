package config

import (
	"strings"
	"testing"
)

func TestIsLoopbackAddr(t *testing.T) {
	loopback := []string{
		"127.0.0.1:8090",
		"127.0.0.2:1",
		"localhost:8090",
		"LocalHost:8090",
		"[::1]:8090",
		"::1",
		"127.0.0.1",
	}
	for _, addr := range loopback {
		if !IsLoopbackAddr(addr) {
			t.Errorf("IsLoopbackAddr(%q) = false, want true", addr)
		}
	}

	public := []string{
		"",
		":8090",
		"0.0.0.0:8090",
		"[::]:8090",
		"::",
		"example.com:8090",
		"10.0.0.5:8090",
		"192.168.1.4:8090",
		"unix:/tmp/socket",
	}
	for _, addr := range public {
		if IsLoopbackAddr(addr) {
			t.Errorf("IsLoopbackAddr(%q) = true, want false", addr)
		}
	}
}

func TestValidRepoName(t *testing.T) {
	valid := []string{
		"o/r",
		"Owner/re.po_1-x",
		"a/b",
		"ekravo/Ekravo-review",
		"some-org/some_repo.v2",
	}
	for _, name := range valid {
		if !ValidRepoName(name) {
			t.Errorf("ValidRepoName(%q) = false, want true", name)
		}
	}

	invalid := []string{
		"",
		" ",
		"o",
		"o/",
		"/r",
		"o/r/extra",
		"..",
		"../etc",
		"o/..",
		"..\\o\\r",
		"o/r?ref=main",
		"o/r#frag",
		"o/r\x01",
		"o/r\x7f",
		"o/r\n",
		"o/r\t",
		"o r/x",
		"o/r%2e%2e",
		"o/r;rm",
		"o/r&x=1",
		strings.Repeat("a", MaxRepoNameLen) + "/b",
	}
	for _, name := range invalid {
		if ValidRepoName(name) {
			t.Errorf("ValidRepoName(%q) = true, want false", name)
		}
	}
}
