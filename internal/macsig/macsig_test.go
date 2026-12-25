package macsig

import "testing"

// Verbatim from a Tendon 0.4.16 bundle: the Go linker's signature, which
// covers the executable and leaves Info.plist and Resources out.
const linkerSigned = `Executable=/Applications/tendon.app/Contents/MacOS/tendon
Identifier=a.out
Format=app bundle with Mach-O thin (arm64)
CodeDirectory v=20400 size=150814 flags=0x20002(adhoc,linker-signed) hashes=4710+0 location=embedded
Signature=adhoc
Info.plist=not bound
TeamIdentifier=not set
Sealed Resources=none
Internal requirements=none
`

const adhocBundle = `Executable=/tmp/Hello.app/Contents/MacOS/Hello
Identifier=com.example.hello
Format=app bundle with Mach-O thin (arm64)
CodeDirectory v=20400 size=1234 flags=0x2(adhoc) hashes=30+7 location=embedded
Signature=adhoc
Info.plist entries=6
TeamIdentifier=not set
Sealed Resources version=2 rules=13 files=1
Internal requirements count=0 size=12
`

const developerID = `Executable=/tmp/Hello.app/Contents/MacOS/Hello
Identifier=com.example.hello
Format=app bundle with Mach-O universal (x86_64 arm64)
CodeDirectory v=20500 size=1234 flags=0x10000(runtime) hashes=30+7 location=embedded
Signature size=9000
Authority=Developer ID Application: Example Co (ABCDE12345)
Authority=Developer ID Certification Authority
Authority=Apple Root CA
Timestamp=25 Dec 2026 at 10:00:00
Info.plist entries=6
TeamIdentifier=ABCDE12345
Runtime Version=15.0.0
Sealed Resources version=2 rules=13 files=1
Internal requirements count=1 size=200
`

const selfSigned = `Executable=/tmp/Hello.app/Contents/MacOS/Hello
Identifier=com.example.hello
CodeDirectory v=20500 size=1234 flags=0x10000(runtime) hashes=30+7 location=embedded
Signature size=1600
Authority=Hello Code Signing
Signed Time=25 Dec 2026 at 10:00:00
Info.plist entries=6
TeamIdentifier=not set
Sealed Resources version=2 rules=13 files=1
`

func TestParseTellsTheSignaturesApart(t *testing.T) {
	cases := []struct {
		name, out    string
		kind         Kind
		id, team     string
		linker, seal bool
		plist        bool
	}{
		{"linker", linkerSigned, Adhoc, "a.out", "", true, false, false},
		{"adhoc bundle", adhocBundle, Adhoc, "com.example.hello", "", false, true, true},
		{"developer id", developerID, DeveloperID, "com.example.hello", "ABCDE12345", false, true, true},
		{"self-signed", selfSigned, Certificate, "com.example.hello", "", false, true, true},
		{"unsigned", "/tmp/x: code object is not signed at all\n", Unsigned, "", "", false, false, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := Parse([]byte(c.out))
			if got.Kind != c.kind || got.Identifier != c.id || got.TeamID != c.team ||
				got.LinkerSigned != c.linker || got.Sealed != c.seal || got.InfoPlist != c.plist {
				t.Fatalf("Parse = %+v", got)
			}
		})
	}
}

func TestParseRequirement(t *testing.T) {
	out := "Executable=/tmp/Hello.app/Contents/MacOS/Hello\n" +
		`designated => identifier "com.example.hello" and certificate root = H"0123abcd"` + "\n"
	want := `identifier "com.example.hello" and certificate root = H"0123abcd"`
	if got := ParseRequirement([]byte(out)); got != want {
		t.Fatalf("ParseRequirement = %q, want %q", got, want)
	}
	if got := ParseRequirement([]byte("# designated => cdhash H\"ab\"\n")); got != `cdhash H"ab"` {
		t.Fatalf("an implicit requirement is still the requirement, got %q", got)
	}
}
