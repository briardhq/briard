package reportcard

import "testing"

func TestOSName(t *testing.T) {
	for _, tc := range []struct{ file, kernel, want string }{
		{"PRETTY_NAME=\"Ubuntu 24.04.3 LTS\"\nNAME=\"Ubuntu\"\n", "6.8.0-49-generic", "Ubuntu 24.04.3 LTS, kernel 6.8.0-49-generic"},
		{"NAME=Arch\n", "6.18.1", "Arch, kernel 6.18.1"},
		{"NAME='Alpine Linux'\nVERSION_ID=3.21\n", "", "Alpine Linux 3.21"},
		{"", "6.1", "Linux, kernel 6.1"},
	} {
		if got := osName(tc.file, tc.kernel); got != tc.want {
			t.Errorf("osName(%q, %q) = %q, want %q", tc.file, tc.kernel, got, tc.want)
		}
	}
}
