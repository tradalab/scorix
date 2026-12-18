package runner

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestTheNSISInstallerLandsWhereAppcastLooks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the makensis stand-in is a shell script")
	}
	bin, root, tempDir := t.TempDir(), t.TempDir(), t.TempDir()
	stub := "#!/bin/sh\nout=$(sed -n 's/^OutFile \"\\(.*\\)\"$/\\1/p' \"$1\")\necho setup > \"$out\"\n"
	if err := os.WriteFile(filepath.Join(bin, "makensis"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	bc := &BuildContext{Root: root, TempDir: tempDir, BinaryName: "MyApp.exe", ArtifactDir: filepath.Join(root, "artifacts"),
		ProductName: "MyApp", Version: "1.2.3", Arch: "arm64", Identifier: "com.example.myapp", SkipSign: true}
	if _, err := buildNSIS(t.Context(), bc); err != nil {
		t.Fatal(err)
	}
	found, err := listInstallers(bc.ArtifactDir)
	if err != nil || len(found) != 1 {
		t.Fatalf("appcast sees %v, %v", found, err)
	}
	name := filepath.Base(found[0])
	if keys := platformKeysForArtifact(name); installerFormat(name) != "nsis" || len(keys) != 1 || keys[0] != "windows-arm64" {
		t.Fatalf("%s is published as %s for %v", name, installerFormat(name), keys)
	}
}

func TestTheNSISInstallerReplacesARunningApp(t *testing.T) {
	script := nsisScript(&BuildContext{ProductName: "MyApp", BinaryName: "MyApp.exe", Identifier: "x"}, "out.exe")
	aside := strings.Index(script, `Rename "$INSTDIR\MyApp.exe" "$INSTDIR\MyApp.exe.old"`)
	write := strings.Index(script, `File "/oname=MyApp.exe"`)
	if aside < 0 || write < aside {
		t.Fatal("Windows refuses to overwrite a running exe; it has to be moved aside first")
	}
	if !strings.Contains(script, "SetErrorLevel 3") {
		t.Fatal("a silent install that failed exits 0, so the updater reports success")
	}
}
