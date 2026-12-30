package reportcard

import "testing"

func TestOSName(t *testing.T) {
	for _, tc := range []struct {
		product, display, build string
		ubr                     uint64
		want                    string
	}{
		{"Windows 10 Home", "25H2", "26200", 7462, "Windows 11 Home 25H2, build 26200.7462"},
		{"Windows 10 Pro", "22H2", "19045", 6456, "Windows 10 Pro 22H2, build 19045.6456"},
		{"Windows Server 2025 Standard", "24H2", "26100", 1, "Windows Server 2025 Standard 24H2, build 26100.1"},
		{"", "", "", 0, "Windows"},
	} {
		if got := osName(tc.product, tc.display, tc.build, tc.ubr); got != tc.want {
			t.Errorf("osName(%q, %q, %q) = %q, want %q", tc.product, tc.display, tc.build, got, tc.want)
		}
	}
}
