package scraper

import "testing"

func TestPublicURL(t *testing.T) {
	for _, raw := range []string{"http://localhost", "http://local.host.local", "https://name:token@example.org", "http://169.254.169.254", "https://10.1.2.3", "http://[::1]", "https://[::ffff:127.0.0.1]", "http://[fe80::1]", "http://127.1", "http://0177.0.0.1", "file:///tmp/log", "https://example.org:8443", "https://100.64.0.1", "https://[64:ff9b::7f00:1]"} {
		if PublicURL(raw) {
			t.Errorf("allowed %s", raw)
		}
	}
	for _, raw := range []string{"https://example.org/a?q=1", "http://example.org:80", "https://8.8.8.8", "https://[2606:4700:4700::1111]"} {
		if !PublicURL(raw) {
			t.Errorf("rejected %s", raw)
		}
	}
}
