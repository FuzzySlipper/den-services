package resources

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRentedHostTTLDefaultsAndIsChecked(t *testing.T) {
	const base = "bind_addr: \"127.0.0.1:0\"\ndatabase_path: \"/x\"\nhttp:\n  read_header_timeout: \"5s\"\nstale_after: \"90s\"\n"
	for _, test := range []struct {
		line string
		want time.Duration
	}{{"", 2 * time.Hour}, {"rented_host_ttl: \"6h\"\n", 6 * time.Hour}, {"rented_host_ttl: \"60s\"\n", 0}, {"rented_host_ttl: \"soon\"\n", 0}} {
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, []byte(base+test.line), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := LoadConfigFromPath(path)
		if (err != nil) != (test.want == 0) || (err == nil && cfg.RentedHostTTL != test.want) {
			t.Fatalf("%q: %+v, %v", test.line, cfg, err)
		}
	}
}
