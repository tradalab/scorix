package runner

import (
	"os/exec"
	"runtime"
	"strings"
	"sync"
)

var (
	msysGPGOnce sync.Once
	msysGPGOn   bool
)

// gpgPath returns p the way the gpg on PATH reads it. Git for Windows ships an
// MSYS gpg (it is the one on GitHub's Windows runners) that is built as a POSIX
// program: it takes a --homedir or --keyring without a leading '/' as relative
// and puts its working directory in front, so C:\Users\... becomes
// /d/a/repo/C:\Users\... and every key operation fails. Gpg4win, a native
// build, wants the Windows path as it is.
func gpgPath(p string) string {
	if runtime.GOOS != "windows" || !msysGPG() {
		return p
	}
	return msysPath(p)
}

// msysPath turns C:\a\b into /c/a/b, the MSYS spelling of the same file.
func msysPath(p string) string {
	p = strings.ReplaceAll(p, `\`, "/")
	if len(p) >= 2 && p[1] == ':' {
		return "/" + strings.ToLower(p[:1]) + p[2:]
	}
	return p
}

// msysGPG reports whether the gpg on PATH is an MSYS build, which names its
// home directory with a POSIX path ("Home: /c/Users/...") where Gpg4win says
// "Home: C:\Users\...".
func msysGPG() bool {
	msysGPGOnce.Do(func() {
		out, err := exec.Command("gpg", "--version").Output()
		if err != nil {
			return
		}
		for line := range strings.SplitSeq(string(out), "\n") {
			if home, ok := strings.CutPrefix(strings.TrimSpace(line), "Home:"); ok {
				msysGPGOn = strings.HasPrefix(strings.TrimSpace(home), "/")
				return
			}
		}
	})
	return msysGPGOn
}
