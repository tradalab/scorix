package runner

import (
	"runtime"
	"testing"
)

func TestMSYSPathSpellsAWindowsPathTheWayAnMSYSGPGReadsIt(t *testing.T) {
	for in, want := range map[string]string{
		`C:\Users\RUNNER~1\AppData\Local\Temp\scorix-keygen-gpg-1`: "/c/Users/RUNNER~1/AppData/Local/Temp/scorix-keygen-gpg-1",
		`d:\a\b.gpg`: "/d/a/b.gpg",
		"/tmp/x":     "/tmp/x",
	} {
		if got := msysPath(in); got != want {
			t.Errorf("msysPath(%q) = %q, want %q", in, got, want)
		}
	}
	if runtime.GOOS != "windows" && gpgPath(`C:\x`) != `C:\x` {
		t.Error("gpgPath rewrote a path off Windows")
	}
}
