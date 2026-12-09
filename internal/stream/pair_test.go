package stream

import (
	"context"
	"strings"
	"testing"
)

func TestIsPrivateOrTailscaleHost(t *testing.T) {
	tests := []struct {
		host string
		want bool
	}{
		{"100.64.0.5", true},
		{"100.127.255.254", true},
		{"192.168.1.42", true},
		{"10.0.0.10", true},
		{"127.0.0.1", true},
		{"cloudrig-box", true},
		{"cloudrig-box.tailnet.ts.net", true},
		{"gaming-pc.local", true},
		{"8.8.8.8", false},
		{"34.126.10.20", false},
		{"example.com", false},
		{"", false},
	}
	for _, tc := range tests {
		if got := isPrivateOrTailscaleHost(tc.host); got != tc.want {
			t.Errorf("isPrivateOrTailscaleHost(%q) = %v, want %v", tc.host, got, tc.want)
		}
	}
}

func TestPairSunshineRejectsPublicHost(t *testing.T) {
	err := PairSunshine(context.Background(), "34.126.10.20", "cloudrig", "secret", "1234")
	if err == nil || !strings.Contains(err.Error(), "public host") {
		t.Fatalf("expected public host rejection, got %v", err)
	}
}
