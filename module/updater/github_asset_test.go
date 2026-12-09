package updater

import (
	"errors"
	"strings"
	"testing"
)

// When the tag and the asset name disagree, installing puts the old build on disk and
// raises the floor to the new number, retiring a version the machine never ran.
func TestChooseAssetRefusesOneThatDoesNotCarryTheVersion(t *testing.T) {
	assets := []githubAsset{
		{Name: "demo-1.0.0-windows-amd64.msi", BrowserDownloadURL: "https://x/old.msi"},
		{Name: "demo-1.0.0-windows-amd64.msi.sig", BrowserDownloadURL: "https://x/old.msi.sig"},
	}
	if _, err := chooseAsset(assets, "windows-amd64", "v2.0.0"); err == nil {
		t.Fatal("a release tagged v2.0.0 accepted the 1.0.0 installer")
	} else if !strings.Contains(err.Error(), "demo-1.0.0-windows-amd64.msi") || !strings.Contains(err.Error(), "2.0.0") {
		t.Errorf("the error names neither side: %v", err)
	}
}

func TestChooseAssetTakesThePlatformAssetForTheVersion(t *testing.T) {
	assets := []githubAsset{
		{Name: "demo-1.2.0-macos-arm64.dmg", BrowserDownloadURL: "https://x/mac.dmg"},
		{Name: "demo-1.2.0-windows-amd64.msi.sig", BrowserDownloadURL: "https://x/win.msi.sig"},
		{Name: "demo-1.2.0-windows-amd64.msi", BrowserDownloadURL: "https://x/win.msi"},
	}
	got, err := chooseAsset(assets, "windows-amd64", "v1.2.0")
	if err != nil {
		t.Fatalf("a matching asset was refused: %v", err)
	}
	if got.Name != "demo-1.2.0-windows-amd64.msi" {
		t.Errorf("picked %q", got.Name)
	}
}

func TestChooseAssetSaysWhenNoAssetFitsThePlatform(t *testing.T) {
	assets := []githubAsset{{Name: "demo-1.2.0-macos-arm64.dmg"}}
	_, err := chooseAsset(assets, "windows-amd64", "v1.2.0")
	if err == nil || !strings.Contains(err.Error(), "windows-amd64") {
		t.Fatalf("err = %v, want it to name the platform", err)
	}
}

func redishubRelease() []githubAsset {
	return []githubAsset{
		{Name: "redishub_1.20.0_amd64.deb", BrowserDownloadURL: "https://x/r.deb"},
		{Name: "redishub_1.20.0_amd64.deb.sig"},
		{Name: "RedisHub-1.20.0-linux-amd64.AppImage", BrowserDownloadURL: "https://x/r.AppImage"},
		{Name: "RedisHub-1.20.0-linux-amd64.AppImage.sig"},
		{Name: "RedisHub-1.20.0-windows-amd64.msi"},
		{Name: "RedisHub-1.20.0-macos-universal.dmg"},
	}
}

func TestAnAppImageCopyIsNeverOfferedTheDebEvenWhenItIsListedFirst(t *testing.T) {
	for _, key := range []string{"linux-amd64", "linux-amd64.appimage"} {
		got, err := chooseAsset(redishubRelease(), key, "v1.20.0")
		if err != nil || got.Name != "RedisHub-1.20.0-linux-amd64.AppImage" {
			t.Errorf("%s: picked %q, err %v", key, got.Name, err)
		}
	}
}

func TestADebCopyIsOfferedTheDebThoughItsNameLacksLinux(t *testing.T) {
	got, err := chooseAsset(redishubRelease(), "linux-amd64.deb", "v1.20.0")
	if err != nil || got.Name != "redishub_1.20.0_amd64.deb" {
		t.Fatalf("picked %q, err %v", got.Name, err)
	}
	if assetFormat(got.Name) != "deb" {
		t.Errorf("format = %q", assetFormat(got.Name))
	}
}

func TestAFormatTheReleaseLacksFallsBackLikeTheAppcast(t *testing.T) {
	assets := []githubAsset{{Name: "RedisHub-1.20.0-linux-amd64.AppImage"}}
	if _, err := chooseAsset(assets, "linux-amd64.deb", "v1.20.0"); !errors.Is(err, ErrPlatformNotInAppcast) {
		t.Fatalf("err = %v, want ErrPlatformNotInAppcast so lookup retries without the format", err)
	}
}

func TestAReleaseWithOnlyADebOffersNothingToAPlainKey(t *testing.T) {
	assets := []githubAsset{{Name: "redishub_1.20.0_amd64.deb"}}
	if got, err := chooseAsset(assets, "linux-amd64", "v1.20.0"); err == nil {
		t.Fatalf("a copy that installs itself was offered %q", got.Name)
	}
}

func TestOnlyASetupExeCountsAsAnInstaller(t *testing.T) {
	assets := []githubAsset{
		{Name: "demo-1.2.0-windows-amd64-portable.exe"},
		{Name: "demo-1.2.0-windows-amd64-setup.exe"},
	}
	got, err := chooseAsset(assets, "windows-amd64", "v1.2.0")
	if err != nil || got.Name != "demo-1.2.0-windows-amd64-setup.exe" {
		t.Fatalf("picked %q, err %v", got.Name, err)
	}
	if f := assetFormat("demo-1.2.0-windows-amd64-portable.exe"); f != "" {
		t.Errorf("a portable exe reads as %q, the CLI's installerFormat says it is no installer", f)
	}
}
