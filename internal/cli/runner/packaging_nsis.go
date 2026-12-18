package runner

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

func buildNSIS(ctx context.Context, bc *BuildContext) (string, error) {
	makensis, err := exec.LookPath("makensis")
	if err != nil {
		return "", fmt.Errorf("makensis not found in PATH - install NSIS (https://nsis.sourceforge.io or `winget install NSIS.NSIS`), or use --format msi")
	}

	if err := signWindows(ctx, bc, filepath.Join(bc.TempDir, bc.BinaryName)); err != nil {
		return "", err
	}

	if err := os.MkdirAll(bc.ArtifactDir, 0o755); err != nil {
		return "", err
	}
	out := filepath.Join(bc.ArtifactDir, fmt.Sprintf("%s-%s-windows-%s-setup.exe", bc.ProductName, orDefault(bc.Version, "0.0.0"), bc.Arch))

	nsi := filepath.Join(bc.TempDir, "installer.nsi")
	if err := os.WriteFile(nsi, []byte(nsisScript(bc, out)), 0o644); err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, makensis, nsi)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("makensis: %w", err)
	}
	if err := signWindows(ctx, bc, out); err != nil {
		return "", err
	}
	return out, nil
}

func nsisScript(bc *BuildContext, out string) string {

	iconLine := ""
	if bc.IconPath != "" {
		if _, err := os.Stat(bc.IconPath); err == nil {
			iconLine = fmt.Sprintf("Icon %q\n", bc.IconPath)
		}
	}

	return fmt.Sprintf(`Unicode true
Name %[1]q
OutFile %[2]q
RequestExecutionLevel user
InstallDir "$LOCALAPPDATA\Programs\%[1]s"
%[5]sSection "Install"
  SetOutPath $INSTDIR
  Delete "$INSTDIR\%[3]s.old"
  ClearErrors
  IfFileExists "$INSTDIR\%[3]s" 0 write
  Rename "$INSTDIR\%[3]s" "$INSTDIR\%[3]s.old"
  IfErrors failed
write:
  SetOverwrite try
  File "/oname=%[3]s" %[4]q
  IfErrors restore
  IfSilent written
  Delete "$INSTDIR\%[3]s.old"
  Goto written
restore:
  Delete "$INSTDIR\%[3]s"
  Rename "$INSTDIR\%[3]s.old" "$INSTDIR\%[3]s"
failed:
  MessageBox MB_ICONSTOP "%[1]s could not be installed. Close it and try again." /SD IDOK
  SetErrorLevel 3
  Quit
written:
  CreateDirectory "$SMPROGRAMS\%[1]s"
  ; No System.AppUserModelID here: NSIS cannot set a shortcut property without a
  ; plugin (WinShell), and requiring one would break every build that lacks it.
  ; Toasts from an NSIS-installed app are attributed to PowerShell; the MSI path
  ; sets the AUMID and gets the app's own name.
  CreateShortcut "$SMPROGRAMS\%[1]s\%[1]s.lnk" "$INSTDIR\%[3]s"
  WriteUninstaller "$INSTDIR\uninstall.exe"
  WriteRegStr HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\%[6]s" "DisplayName" %[1]q
  WriteRegStr HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\%[6]s" "DisplayVersion" %[7]q
  WriteRegStr HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\%[6]s" "Publisher" %[8]q
  WriteRegStr HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\%[6]s" "UninstallString" "$\"$INSTDIR\uninstall.exe$\""
SectionEnd
Section "Uninstall"
  Delete "$INSTDIR\%[3]s"
  Delete "$INSTDIR\%[3]s.old"
  Delete "$INSTDIR\uninstall.exe"
  RMDir $INSTDIR
  Delete "$SMPROGRAMS\%[1]s\%[1]s.lnk"
  RMDir "$SMPROGRAMS\%[1]s"
  DeleteRegKey HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\%[6]s"
SectionEnd
`, bc.ProductName, out, bc.BinaryName, filepath.Join(bc.TempDir, bc.BinaryName), iconLine, bc.Identifier, orDefault(bc.Version, "0.0.0"), orDefault(bc.Manufacturer, bc.ProductName))
}
