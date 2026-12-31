package runner

import (
	"bytes"
	"cmp"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	texttemplate "text/template"
	"time"

	"github.com/tradalab/scorix/internal/cli/template"
	"gopkg.in/yaml.v3"
)

// The host library is recopied from go.mod's scorix on every sync because the
// JNI contract between it and the app's c-shared lib has no version of its own.
const (
	androidMinSDK        = 24
	androidActivity      = "dev.scorix.ScorixActivity"
	androidGradleVersion = "8.10.2"
	androidLibName       = "libscorixapp.so"
	scorixModule         = "github.com/tradalab/scorix"
)

type androidABI struct {
	Name   string
	GOARCH string
	GOARM  string
	Triple string
}

var androidABIs = []androidABI{
	{Name: "arm64-v8a", GOARCH: "arm64", Triple: "aarch64-linux-android"},
	{Name: "x86_64", GOARCH: "amd64", Triple: "x86_64-linux-android"},
	{Name: "armeabi-v7a", GOARCH: "arm", GOARM: "7", Triple: "armv7a-linux-androideabi"},
	{Name: "x86", GOARCH: "386", Triple: "i686-linux-android"},
}

var defaultAndroidABIs = []string{"arm64-v8a", "x86_64"}

type MobileOptions struct {
	Dir          string
	Platform     string
	ABIs         []string
	Release      bool
	Bundle       bool
	SkipFrontend bool
	Device       string
	DevURL       string
	Docker       bool
	Simulator    bool
	Report       string
	JSONOut      io.Writer
}

type MobileResult struct {
	Platform  string          `json:"platform"`
	Project   string          `json:"project,omitempty"`
	Libraries []string        `json:"libraries,omitempty"`
	Output    string          `json:"output,omitempty"`
	Signed    *bool           `json:"signed,omitempty"`
	AppID     string          `json:"appId,omitempty"`
	Manifest  *ManifestReport `json:"manifest,omitempty"`
}

func MobileInit(ctx context.Context, opt MobileOptions) error {
	return mobileRun(opt, "mobile init", func(res *MobileResult) error { return mobileInit(ctx, opt, res) })
}

func MobileSync(ctx context.Context, opt MobileOptions) error {
	return mobileRun(opt, "mobile sync", func(res *MobileResult) error {
		_, err := mobileSync(ctx, opt, res)
		return err
	})
}

func MobileBuild(ctx context.Context, opt MobileOptions) error {
	return mobileRun(opt, "mobile build", func(res *MobileResult) error {
		if opt.Docker {
			return mobileBuildDocker(ctx, opt, res)
		}
		return mobileBuild(ctx, opt, res)
	})
}

func MobileDev(ctx context.Context, opt MobileOptions) error {
	return mobileRun(opt, "mobile dev", func(res *MobileResult) error { return mobileDev(ctx, opt, res) })
}

// MobileInstall builds a debug APK for the device mobile dev would pick, USB or Wi-Fi, and
// installs it there without starting it.
func MobileInstall(ctx context.Context, opt MobileOptions) error {
	return mobileRun(opt, "mobile install", func(res *MobileResult) error { return mobileInstall(ctx, opt, res) })
}

func mobileRun(opt MobileOptions, command string, run func(*MobileResult) error) error {
	res := &MobileResult{Platform: opt.Platform}
	err := checkMobilePlatform(opt.Platform)
	if err == nil {
		err = run(res)
	}
	if opt.JSONOut != nil {
		return EmitJSON(opt.JSONOut, command, res, err)
	}
	return err
}

func checkMobilePlatform(p string) error {
	switch p {
	case "android":
		return nil
	case "ios":
		return nil
	}
	return UsageError(fmt.Errorf("unknown mobile platform %q (want android or ios)", p))
}

func mobileInit(ctx context.Context, opt MobileOptions, res *MobileResult) error {
	if opt.Platform == "ios" {
		return iosInit(ctx, opt, res)
	}
	bc, err := resolveBuildContext(opt.Dir, "android", "arm64")
	if err != nil {
		return err
	}
	dir := filepath.Join(bc.Root, "android")
	res.Project = dir
	if _, err := os.Stat(dir); err == nil {
		return exitErrorf(ExitFailed, "exists", "%s already exists and belongs to the app now; delete it to start over", dir)
	}
	appID, err := androidAppID(bc.Identifier)
	if err != nil {
		return err
	}
	res.AppID = appID
	data := map[string]any{"Name": bc.AppName}
	fmt.Printf("==> Creating Android project in %s\n", dir)
	if err := writeTemplateFS("static/mobile/android", dir, data); err != nil {
		return err
	}
	if err := writeAndroidSettings(dir, nil); err != nil {
		return err
	}
	gradle, err := exec.LookPath("gradle")
	if err != nil {
		fmt.Println("warning: gradle not found - no wrapper written; install Gradle and run `gradle wrapper` in android/, or build with Android Studio")
		return nil
	}
	fmt.Printf("==> gradle wrapper --gradle-version %s\n", androidGradleVersion)
	cmd := exec.CommandContext(ctx, gradle, "wrapper", "--gradle-version", androidGradleVersion)
	cmd.Dir = dir
	cmd.Stdout = os.Stdout
	var stderr strings.Builder
	cmd.Stderr = io.MultiWriter(os.Stderr, &stderr)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("gradle wrapper: %w", toolchainError(err, stderr.String()))
	}
	return nil
}

func mobileSync(ctx context.Context, opt MobileOptions, res *MobileResult) (*BuildContext, error) {
	if opt.Platform == "ios" {
		return iosSync(ctx, opt, res)
	}
	bc, err := resolveBuildContext(opt.Dir, "android", "arm64")
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(bc.Root, "android")
	res.Project = dir
	if _, err := os.Stat(filepath.Join(dir, "settings.gradle.kts")); err != nil {
		return nil, exitErrorf(ExitFailed, "not_initialized", "no Android project in %s - run `scorix mobile init android` first", dir)
	}
	abis, err := selectAndroidABIs(opt.ABIs)
	if err != nil {
		return nil, err
	}
	sdk, err := findAndroidSDK()
	if err != nil {
		return nil, err
	}
	ndk, err := findAndroidNDK(sdk)
	if err != nil {
		return nil, err
	}

	modDir, err := scorixModuleDir(ctx, bc.Root)
	if err != nil {
		return nil, err
	}
	host := filepath.Join(modDir, "mobile", "android", "scorix")
	if _, err := os.Stat(filepath.Join(host, "build.gradle.kts")); err != nil {
		return nil, fmt.Errorf("the scorix in go.mod (%s) has no Android host library - it needs a version with Android support", modDir)
	}
	hostDst := filepath.Join(dir, ".scorix", "host")
	fmt.Printf("==> Copying host library %s -> %s\n", host, hostDst)
	if err := os.RemoveAll(hostDst); err != nil {
		return nil, err
	}
	if err := copySourceTree(host, hostDst); err != nil {
		return nil, err
	}
	mods, err := androidAppModules(bc.Root, bc.cfg)
	if err != nil {
		return nil, err
	}
	modules := androidModulesFor(mods, bc.cfg)
	if w := androidWidgetWarning(mods, bc.cfg); w != "" {
		fmt.Println(w)
	}
	if err := copyAndroidModules(filepath.Dir(host), dir, modules); err != nil {
		return nil, err
	}
	if err := writeAndroidSettings(dir, modules); err != nil {
		return nil, err
	}
	if err := copyInventory(filepath.Dir(host), dir); err != nil {
		return nil, err
	}
	if w := androidSettingsWarning(dir, modules); w != "" {
		fmt.Println(w)
	}

	if err := writeAndroidVersion(dir, bc.Version); err != nil {
		return nil, err
	}
	if err := writeAndroidGradle(dir, bc, modules); err != nil {
		return nil, err
	}
	if err := writeAndroidManifest(dir, bc); err != nil {
		return nil, err
	}

	if opt.SkipFrontend {
		fmt.Println("==> Skipping frontend build (using existing .scorix/dist)")
	} else if err := buildFrontend(ctx, bc); err != nil {
		return nil, err
	}
	if err := ensureDist(bc); err != nil {
		return nil, err
	}
	warnUnpinnedAssets(bc.DistDir)

	jni := filepath.Join(dir, "app", "src", "main", "jniLibs")
	if err := os.RemoveAll(jni); err != nil {
		return nil, err
	}
	for _, abi := range abis {
		out := filepath.Join(jni, abi.Name, androidLibName)
		if err := goBuildAndroid(ctx, bc, ndk, abi, out); err != nil {
			return nil, err
		}
		res.Libraries = append(res.Libraries, out)
	}
	return bc, nil
}

func goBuildAndroid(ctx context.Context, bc *BuildContext, ndk string, abi androidABI, out string) error {
	cc, err := ndkClang(ndk, abi)
	if err != nil {
		return err
	}
	ld := append([]string{"-s", "-w"}, bc.Ldflags...)
	args := []string{"build", "-buildmode=c-shared", "-trimpath", "-ldflags", strings.Join(ld, " ")}
	if len(bc.Tags) > 0 {
		args = append(args, "-tags", strings.Join(bc.Tags, ","))
	}
	args = append(args, "-o", out, ".")
	cgoLD := strings.TrimSpace(os.Getenv("CGO_LDFLAGS") + " -Wl,-z,max-page-size=16384")
	env := append(os.Environ(), "GOOS=android", "GOARCH="+abi.GOARCH, "CGO_ENABLED=1", "CC="+cc, "CGO_LDFLAGS="+cgoLD)
	if abi.GOARM != "" {
		env = append(env, "GOARM="+abi.GOARM)
	}
	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Dir = bc.Root
	cmd.Env = env
	cmd.Stdout = os.Stdout
	var stderr strings.Builder
	cmd.Stderr = io.MultiWriter(os.Stderr, &stderr)
	fmt.Printf("==> [%s] GOOS=android GOARCH=%s go %s\n", abi.Name, abi.GOARCH, strings.Join(args, " "))
	if err := cmd.Run(); err != nil {
		return toolchainError(err, stderr.String())
	}
	if err := os.Remove(strings.TrimSuffix(out, ".so") + ".h"); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func mobileBuild(ctx context.Context, opt MobileOptions, res *MobileResult) error {
	if opt.Platform == "ios" {
		return iosBuild(ctx, opt, res)
	}
	if opt.Bundle && !opt.Release {
		return UsageError(errors.New("--aab needs --release: an app bundle is what goes to the store"))
	}
	bc, err := mobileSync(ctx, opt, res)
	if err != nil {
		return err
	}
	dir := res.Project
	out, err := gradleAssemble(ctx, dir, opt)
	if err != nil {
		return err
	}
	res.Manifest, err = androidManifestReport(dir, bc, opt.Release)
	if werr := writeManifestReport(opt.Report, res.Manifest); werr != nil {
		return werr
	}
	if err != nil {
		return err
	}
	name := fmt.Sprintf("%s-%s-android", bc.AppName, bc.Version)
	if !opt.Release {
		name += "-debug"
	} else {
		signed := os.Getenv("SCORIX_ANDROID_KEYSTORE") != ""
		res.Signed = &signed
		if !signed {
			name += "-unsigned"
			fmt.Println("warning: release build is unsigned - set SCORIX_ANDROID_KEYSTORE, SCORIX_ANDROID_KEYSTORE_PASSWORD, SCORIX_ANDROID_KEY_ALIAS and SCORIX_ANDROID_KEY_PASSWORD to sign it")
		}
	}
	dst := filepath.Join(bc.ArtifactDir, name+filepath.Ext(out))
	if err := copyFile(out, dst); err != nil {
		return err
	}
	res.Output = dst
	fmt.Printf("==> Built %s\n", dst)
	return nil
}

func gradleAssemble(ctx context.Context, dir string, opt MobileOptions) (string, error) {
	gradle, err := gradleCommand(dir)
	if err != nil {
		return "", err
	}
	task, out := ":app:assembleDebug", filepath.Join("app", "build", "outputs", "apk", "debug", "app-debug.apk")
	switch {
	case opt.Bundle:
		task, out = ":app:bundleRelease", filepath.Join("app", "build", "outputs", "bundle", "release", "app-release.aab")
	case opt.Release:
		task, out = ":app:assembleRelease", filepath.Join("app", "build", "outputs", "apk", "release", "app-release.apk")
		if os.Getenv("SCORIX_ANDROID_KEYSTORE") == "" {
			out = filepath.Join("app", "build", "outputs", "apk", "release", "app-release-unsigned.apk")
		}
	}
	cmd := exec.CommandContext(ctx, gradle, task)
	cmd.Dir = dir
	cmd.Env = os.Environ()
	if sdk, err := findAndroidSDK(); err == nil && os.Getenv("ANDROID_HOME") == "" {
		cmd.Env = append(cmd.Env, "ANDROID_HOME="+sdk)
	}
	cmd.Stdout = os.Stdout
	var stderr strings.Builder
	cmd.Stderr = io.MultiWriter(os.Stderr, &stderr)
	fmt.Printf("==> %s %s\n", filepath.Base(gradle), task)
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("gradle %s: %w", task, toolchainError(err, stderr.String()))
	}
	return filepath.Join(dir, out), nil
}

func gradleCommand(dir string) (string, error) {
	wrapper := "gradlew"
	if runtime.GOOS == "windows" {
		wrapper = "gradlew.bat"
	}
	if p := filepath.Join(dir, wrapper); fileExists(p) {
		return p, nil
	}
	if p, err := exec.LookPath("gradle"); err == nil {
		return p, nil
	}
	return "", exitErrorf(ExitMissing, "missing_prerequisite", "no gradlew in %s and no gradle in PATH - install Gradle >= %s, then `gradle wrapper` there", dir, androidGradleVersion)
}

func mobileInstall(ctx context.Context, opt MobileOptions, res *MobileResult) error {
	if opt.Platform == "ios" {
		return exitErrorf(ExitUsage, "usage", "mobile install ios is not there yet; build with --simulator and install it with xcrun simctl install")
	}
	_, err := buildAndInstall(ctx, opt, res)
	return err
}

func buildAndInstall(ctx context.Context, opt MobileOptions, res *MobileResult) (func(args ...string) *exec.Cmd, error) {
	opt.Release, opt.Bundle = false, false
	adbRun, err := systemADB()
	if err != nil {
		return nil, err
	}
	target, err := resolveDevice(ctx, adbRun, opt.Device)
	if err != nil {
		return nil, err
	}
	opt.Device = target.Serial
	opt.ABIs = deviceABIs(opt.ABIs, target)
	fmt.Printf("==> Device %s (%s, %s)\n", target.Name, target.Serial, target.ABI)
	if err := mobileBuild(ctx, opt, res); err != nil {
		return nil, err
	}
	dev, err := deviceCmd(ctx, opt.Device)
	if err != nil {
		return nil, err
	}
	appID, err := apkAppID(ctx, res.Output, filepath.Dir(res.Project), true)
	if err != nil {
		return nil, err
	}
	res.AppID = appID
	return dev, installAPK(dev, res.Output, appID)
}

func deviceABIs(asked []string, target DeviceRecord) []string {
	if len(asked) == 0 && slices.ContainsFunc(androidABIs, func(a androidABI) bool { return a.Name == target.ABI }) {
		return []string{target.ABI}
	}
	return asked
}

func mobileDev(ctx context.Context, opt MobileOptions, res *MobileResult) error {
	if opt.Platform == "ios" {
		return exitErrorf(ExitUsage, "usage", "mobile dev ios is not there yet; build with --simulator and install it with xcrun simctl install")
	}
	dev, err := buildAndInstall(ctx, opt, res)
	if err != nil {
		return err
	}
	appID := res.AppID
	root := filepath.Dir(res.Project)

	devURL := opt.DevURL
	if devURL == "" && fileExists(filepath.Join(root, "shell", "package.json")) {
		port := devServerPort(filepath.Join(root, "scorix.yaml"))
		fmt.Printf("==> Starting shell dev server (pnpm dev) on port %d...\n", port)
		srv := exec.CommandContext(ctx, "pnpm", "dev")
		srv.Dir = filepath.Join(root, "shell")
		srv.Env = append(os.Environ(), "PORT="+strconv.Itoa(port))
		srv.Stdout, srv.Stderr = os.Stdout, os.Stderr
		if err := srv.Start(); err != nil {
			return fmt.Errorf("start shell dev server: %w", err)
		}
		defer func() { _ = srv.Process.Kill() }()
		devURL = fmt.Sprintf("http://localhost:%d", port)
		if err := waitForServer(ctx, devURL, 60*time.Second); err != nil {
			return err
		}
	}
	start := []string{"shell", "am", "start", "-n", launcherActivity(dev, appID)}
	if devURL != "" {
		port := devURL[strings.LastIndexByte(devURL, ':')+1:]
		port = strings.TrimRight(port, "/")
		if err := dev("reverse", "tcp:"+port, "tcp:"+port).Run(); err != nil {
			return fmt.Errorf("adb reverse: %w", err)
		}
		start = append(start, "--es", "scorix.devUrl", devURL)
		fmt.Printf("==> Frontend from %s (HMR)\n", devURL)
	}
	return startAndFollow(dev, appID, start)
}

func deviceCmd(ctx context.Context, serial string) (func(args ...string) *exec.Cmd, error) {
	adb, err := findADB()
	if err != nil {
		return nil, err
	}
	return func(args ...string) *exec.Cmd {
		if serial != "" {
			args = append([]string{"-s", serial}, args...)
		}
		c := exec.CommandContext(ctx, adb, args...)
		c.Stdout, c.Stderr = os.Stdout, os.Stderr
		return c
	}, nil
}

func installAPK(dev func(args ...string) *exec.Cmd, apk, appID string) error {
	fmt.Printf("==> adb install -r %s\n", apk)
	install := dev("install", "-r", apk)
	var installOut strings.Builder
	install.Stdout = io.MultiWriter(os.Stdout, &installOut)
	install.Stderr = io.MultiWriter(os.Stderr, &installOut)
	if err := install.Run(); err != nil {
		if strings.Contains(installOut.String(), "INSTALL_FAILED_UPDATE_INCOMPATIBLE") {
			return fmt.Errorf("%s is already installed with another signing key (a release build?) - `adb uninstall %s` removes it and its data, then run again; or set applicationIdSuffix for debug in android/app/build.gradle.kts so both fit on the phone", appID, appID)
		}
		return fmt.Errorf("adb install: %w", toolchainError(err, installOut.String()))
	}
	return nil
}

func startAndFollow(dev func(args ...string) *exec.Cmd, appID string, start []string) error {
	_ = dev("shell", "am", "force-stop", appID).Run()
	if err := dev(start...).Run(); err != nil {
		return fmt.Errorf("adb am start: %w", err)
	}

	var pid string
	for i := 0; i < 50 && pid == ""; i++ {
		c := dev("shell", "pidof", appID)
		c.Stdout = nil
		b, _ := c.Output()
		pid = strings.TrimSpace(string(b))
		if pid == "" {
			time.Sleep(200 * time.Millisecond)
		}
	}
	if pid == "" {
		return fmt.Errorf("%s did not start - see `adb logcat -b crash`", appID)
	}
	fmt.Printf("==> Following the log of %s (pid %s); Ctrl+C to stop\n", appID, pid)
	return dev("logcat", "--pid="+pid, "-v", "time").Run()
}

func selectAndroidABIs(names []string) ([]androidABI, error) {
	if len(names) == 0 {
		names = defaultAndroidABIs
	}
	var out []androidABI
	for _, n := range names {
		found := false
		for _, a := range androidABIs {
			if a.Name == n {
				out = append(out, a)
				found = true
				break
			}
		}
		if !found {
			return nil, UsageError(fmt.Errorf("unknown Android ABI %q (want arm64-v8a, x86_64, armeabi-v7a or x86)", n))
		}
	}
	return out, nil
}

func androidAppID(identifier string) (string, error) {
	if identifier == "" {
		return "", fmt.Errorf("app.identifier is empty in scorix.yaml - Android needs it as the application ID (e.g. com.example.myapp)")
	}
	id := strings.ReplaceAll(identifier, "-", "_")
	segs := strings.Split(id, ".")
	valid := len(segs) >= 2
	for _, s := range segs {
		if !javaSegment.MatchString(s) {
			valid = false
		}
	}
	if !valid {
		return "", fmt.Errorf("app.identifier %q cannot be an Android application ID: it needs two or more dot-separated parts, each starting with a letter", identifier)
	}
	return id, nil
}

func writeAndroidVersion(dir, version string) error {
	p := filepath.Join(dir, ".scorix", "version.properties")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	body := fmt.Sprintf("versionName=%s\nversionCode=%d\n", version, androidVersionCode(version))
	return os.WriteFile(p, []byte(body), 0o644)
}

var javaSegment = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*$`)

func androidVersionCode(version string) int {
	core := strings.SplitN(strings.TrimPrefix(version, "v"), "-", 2)[0]
	parts := strings.Split(core, ".")
	code := 0
	for i, mul := range []int{1_000_000, 1_000, 1} {
		if i >= len(parts) {
			break
		}
		n, err := strconv.Atoi(parts[i])
		if err != nil || n < 0 || (i > 0 && n >= 1000) {
			return 1
		}
		code += n * mul
	}
	return max(code, 1)
}

func apkAppID(ctx context.Context, apk, root string, debug bool) (string, error) {
	if aapt2 := findAAPT2(); aapt2 != "" {
		b, err := exec.CommandContext(ctx, aapt2, "dump", "packagename", apk).Output()
		if id := strings.TrimSpace(string(b)); err == nil && id != "" {
			return id, nil
		}
	}
	fmt.Println("warning: aapt2 could not read the APK's application ID; using the one scorix.yaml gives")
	meta, err := loadAppMetadata(root)
	if err != nil {
		return "", err
	}
	id, err := androidAppID(meta.App.Identifier)
	if err != nil {
		return "", err
	}
	if debug {
		cfg, err := loadProjectConfig(filepath.Join(root, "scorix.yaml"))
		if err != nil {
			return "", err
		}
		id += debugIDSuffix(cfg)
	}
	return id, nil
}

func launcherActivity(dev func(args ...string) *exec.Cmd, appID string) string {
	c := dev("shell", "cmd", "package", "resolve-activity", "--brief",
		"-a", "android.intent.action.MAIN", "-c", "android.intent.category.LAUNCHER", appID)
	c.Stdout = nil
	b, _ := c.Output()
	lines := strings.Fields(string(b))
	if n := len(lines); n > 0 && strings.HasPrefix(lines[n-1], appID+"/") {
		return lines[n-1]
	}
	return appID + "/" + androidActivity
}

func findAAPT2() string {
	sdk, err := findAndroidSDK()
	if err != nil {
		return ""
	}
	name := "aapt2"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	dir := filepath.Join(sdk, "build-tools")
	entries, _ := os.ReadDir(dir)
	var vers []string
	for _, e := range entries {
		if fileExists(filepath.Join(dir, e.Name(), name)) {
			vers = append(vers, e.Name())
		}
	}
	if len(vers) == 0 {
		return ""
	}
	sort.Slice(vers, func(i, j int) bool { return versionLess(vers[i], vers[j]) })
	return filepath.Join(dir, vers[len(vers)-1], name)
}

// AndroidConfig is the `android:` block of scorix.yaml, read by `scorix mobile sync`.
type AndroidConfig struct {
	// DebugIDSuffix goes on the debug build's application ID so it installs beside the release
	// one. Unset means ".dev"; "" keeps one ID, for an app whose ID is registered elsewhere (Firebase).
	DebugIDSuffix *string `yaml:"debug_id_suffix"`
	// Widgets are the home-screen widgets the launcher lists, read when the widget module is on.
	Widgets []AndroidWidget `yaml:"widgets"`
	// MediaPlaybackRequiresUserGesture false lets a page play audio and video without a tap first.
	MediaPlaybackRequiresUserGesture *bool `yaml:"media_playback_requires_user_gesture"`
	// BackgroundRefresh true redraws widgets and re-arms notification alarms about daily, just after
	// midnight, from what the app stored, without starting Go or the page.
	BackgroundRefresh bool `yaml:"background_refresh"`
	// Shortcuts are the static launcher shortcuts, shown on a long press of the app icon.
	Shortcuts []AndroidShortcut `yaml:"shortcuts"`
	// DeepLinks are the http and https links that open the app, verified as App Links unless turned off.
	DeepLinks []AndroidDeepLink `yaml:"deep_links"`
	// Permissions the app needs beyond its scorix modules' own, such as INTERNET; a bare name
	// gets the android.permission. prefix. Sync declares them, and the build report accepts them.
	Permissions []string `yaml:"permissions"`
	// ManifestCheck is warn (unset), error or off: what a build does on a permission no source declares.
	ManifestCheck string `yaml:"manifest_check"`
}

type AndroidWidget struct {
	// ID is the kind SetTimeline names, and what the generated provider class is named after.
	ID    string `yaml:"id"`
	Label string `yaml:"label"`
	// Labels are the label per language, set by writing label as a map such as {en: Today, vi: Hôm nay};
	// its default key, else its first, is also Label.
	Labels []WidgetLabel `yaml:"-"`
	// Layout is "card" (the default) or "clock", which rearrange themselves as the widget is resized, or "grid".
	Layout string `yaml:"layout"`
	// Size is the cells the widget takes when placed, as WxH: 2x2 unless set, 4x4 for a grid.
	Size string `yaml:"size"`
	// Preview is a PNG, relative to scorix.yaml, that the launcher's widget list shows. Without it the
	// list shows the layout with no text, except where Android 15 takes the one SetTimeline draws.
	Preview string `yaml:"preview"`
}

type WidgetLabel struct {
	Lang, Text string
}

func (w *AndroidWidget) UnmarshalYAML(n *yaml.Node) error {
	type plain AndroidWidget
	rest, label := *n, &yaml.Node{}
	rest.Content = nil
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == "label" {
			label = n.Content[i+1]
			continue
		}
		rest.Content = append(rest.Content, n.Content[i], n.Content[i+1])
	}
	if err := rest.Decode((*plain)(w)); err != nil {
		return err
	}
	var err error
	w.Label, w.Labels, err = decodeLabel(label, "android.widgets")
	return err
}

func decodeLabel(label *yaml.Node, key string) (string, []WidgetLabel, error) {
	var text string
	var labels []WidgetLabel
	switch label.Kind {
	case 0:
	case yaml.ScalarNode:
		text = label.Value
	case yaml.MappingNode:
		for i := 0; i+1 < len(label.Content); i += 2 {
			k, v := label.Content[i], label.Content[i+1]
			if v.Kind != yaml.ScalarNode {
				return "", nil, fmt.Errorf("line %d: %s label %s must be text", v.Line, key, k.Value)
			}
			labels = append(labels, WidgetLabel{Lang: k.Value, Text: v.Value})
		}
		for _, l := range labels {
			if l.Lang == "default" {
				text = l.Text
			}
		}
		if text == "" && len(labels) > 0 {
			text = labels[0].Text
		}
	default:
		return "", nil, fmt.Errorf("line %d: %s label must be text or a map of language to text", label.Line, key)
	}
	return text, labels, nil
}

type androidWidget struct {
	ID, Label, Layout, Class, Preview             string
	Width, Height, MinWidth, MinHeight, MinResize int
	Default                                       string
	Labels                                        []WidgetLabel
}

var (
	widgetIDRe   = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
	widgetSizeRe = regexp.MustCompile(`^([1-6])x([1-6])$`)
	widgetLangRe = regexp.MustCompile(`^([a-z]{2,3})(?:-r?([A-Z]{2}))?$`)
	pngSignature = []byte("\x89PNG\r\n\x1a\n")
)

func androidWidgets(root string, cfg *ProjectConfig, on bool) ([]androidWidget, error) {
	var decl []AndroidWidget
	if cfg != nil && cfg.Android != nil {
		decl = cfg.Android.Widgets
	}
	if !on {
		if len(decl) > 0 {
			return nil, UsageError(fmt.Errorf("android.widgets is set but the widget module is off: register widget.New() or remove android.widgets"))
		}
		return nil, nil
	}
	if len(decl) == 0 {
		return nil, UsageError(fmt.Errorf("the widget module is on but android.widgets declares none, e.g.\n  android:\n    widgets:\n      - { id: today, label: Today }"))
	}
	seen := map[string]bool{}
	var out []androidWidget
	for _, d := range decl {
		if !widgetIDRe.MatchString(d.ID) || seen[widgetClass(d.ID)] {
			return nil, UsageError(fmt.Errorf("android.widgets id %q must be unique and lowercase letters, digits or _, starting with a letter", d.ID))
		}
		seen[widgetClass(d.ID)] = true
		if d.Label == "" {
			return nil, UsageError(fmt.Errorf("android.widgets %s needs a label: the launcher lists the widget under it", d.ID))
		}
		w := androidWidget{ID: d.ID, Layout: d.Layout, Class: widgetClass(d.ID), MinResize: 40}
		switch w.Layout {
		case "", "card", "clock":
			w.Layout, w.Width, w.Height = cmp.Or(w.Layout, "card"), 2, 2
		case "grid":
			w.Width, w.Height, w.MinResize = 4, 4, 180
		default:
			return nil, UsageError(fmt.Errorf("android.widgets %s layout %q must be card, clock or grid", d.ID, d.Layout))
		}
		if d.Size != "" {
			m := widgetSizeRe.FindStringSubmatch(d.Size)
			if m == nil {
				return nil, UsageError(fmt.Errorf("android.widgets %s size %q must be cells as WxH, each 1 to 6, e.g. 2x2", d.ID, d.Size))
			}
			w.Width, w.Height = int(m[1][0]-'0'), int(m[2][0]-'0')
		}
		w.MinWidth, w.MinHeight = 70*w.Width-30, 70*w.Height-30
		if d.Preview != "" {
			w.Preview = d.Preview
			if !filepath.IsAbs(w.Preview) {
				w.Preview = filepath.Join(root, w.Preview)
			}
			if png, err := os.ReadFile(w.Preview); err != nil || !bytes.HasPrefix(png, pngSignature) || !strings.EqualFold(filepath.Ext(d.Preview), ".png") {
				return nil, UsageError(fmt.Errorf("android.widgets %s preview %q must be a PNG file, relative to scorix.yaml", d.ID, d.Preview))
			}
		}
		var label strings.Builder
		if err := xml.EscapeText(&label, []byte(d.Label)); err != nil {
			return nil, err
		}
		w.Label = label.String()
		if len(d.Labels) > 0 {
			w.Label, w.Default = "@string/scorix_widget_label_"+d.ID, androidString(d.Label)
		}
		qualified, err := qualifyLabels("android.widgets", d.ID, d.Labels)
		if err != nil {
			return nil, err
		}
		w.Labels = qualified
		out = append(out, w)
	}
	return out, nil
}

func qualifyLabels(key, id string, labels []WidgetLabel) ([]WidgetLabel, error) {
	var out []WidgetLabel
	for _, l := range labels {
		if l.Lang == "default" {
			continue
		}
		m := widgetLangRe.FindStringSubmatch(l.Lang)
		if m == nil {
			return nil, UsageError(fmt.Errorf("%s %s label language %q must be a code such as vi or pt-BR, or default", key, id, l.Lang))
		}
		if l.Text == "" {
			return nil, UsageError(fmt.Errorf("%s %s label %s is empty", key, id, l.Lang))
		}
		q := m[1]
		if m[2] != "" {
			q += "-r" + m[2]
		}
		out = append(out, WidgetLabel{Lang: q, Text: androidString(l.Text)})
	}
	return out, nil
}

func androidString(s string) string {
	s = strings.NewReplacer(`\`, `\\`, `'`, `\'`, `"`, `\"`, "\n", `\n`).Replace(s)
	if strings.HasPrefix(s, "@") || strings.HasPrefix(s, "?") {
		s = `\` + s
	}
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

func writeWidgetLabels(out string, widgets []androidWidget) error {
	files := map[string][]string{}
	for _, w := range widgets {
		if w.Default == "" {
			continue
		}
		name := "scorix_widget_label_" + w.ID
		files["values"] = append(files["values"], fmt.Sprintf("    <string name=%q>%s</string>", name, w.Default))
		for _, l := range w.Labels {
			files["values-"+l.Lang] = append(files["values-"+l.Lang], fmt.Sprintf("    <string name=%q>%s</string>", name, l.Text))
		}
	}
	for dir, lines := range files {
		if err := os.MkdirAll(filepath.Join(out, "res", dir), 0o755); err != nil {
			return err
		}
		body := "<?xml version=\"1.0\" encoding=\"utf-8\"?>\n<!-- Code generated by scorix mobile sync from android.widgets in scorix.yaml. DO NOT EDIT. -->\n<resources>\n" +
			strings.Join(lines, "\n") + "\n</resources>\n"
		if err := os.WriteFile(filepath.Join(out, "res", dir, "scorix_widget_labels.xml"), []byte(body), 0o644); err != nil {
			return err
		}
	}
	return nil
}

func widgetClass(id string) string {
	var b strings.Builder
	for _, part := range strings.Split(id, "_") {
		if part != "" {
			b.WriteString(strings.ToUpper(part[:1]) + part[1:])
		}
	}
	return b.String() + "Widget"
}

func writeAndroidWidgets(dir string, widgets []androidWidget) error {
	out := filepath.Join(dir, ".scorix", "widgets")
	if err := os.RemoveAll(out); err != nil || len(widgets) == 0 {
		return err
	}
	render := func(name, path string, data any) error {
		src, err := template.ReadFile(name)
		if err != nil {
			return err
		}
		tpl, err := texttemplate.New(filepath.Base(name)).Parse(src)
		if err != nil {
			return err
		}
		var b strings.Builder
		if err := tpl.Execute(&b, data); err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		return os.WriteFile(path, []byte(b.String()), 0o644)
	}
	if err := render(template.MobileWidgets, filepath.Join(out, "kotlin", "dev", "scorix", "app", "ScorixWidgets.kt"), widgets); err != nil {
		return err
	}
	if err := writeWidgetLabels(out, widgets); err != nil {
		return err
	}
	for _, w := range widgets {
		if err := render(template.MobileWidgetInfo, filepath.Join(out, "res", "xml", "scorix_widget_"+w.ID+".xml"), w); err != nil {
			return err
		}
		if w.Preview != "" {
			png, err := os.ReadFile(w.Preview)
			if err != nil {
				return err
			}
			drawable := filepath.Join(out, "res", "drawable-nodpi")
			if err := os.MkdirAll(drawable, 0o755); err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(drawable, "scorix_widget_preview_"+w.ID+".png"), png, 0o644); err != nil {
				return err
			}
		}
	}
	return nil
}

var idSuffixRe = regexp.MustCompile(`^(\.[A-Za-z][A-Za-z0-9_]*)+$`)

func checkIDSuffix(cfg *ProjectConfig) error {
	if s := debugIDSuffix(cfg); s != "" && !idSuffixRe.MatchString(s) {
		return UsageError(fmt.Errorf("android.debug_id_suffix %q must look like \".dev\" (dot-led segments of letters, digits, _), or be \"\" for none", s))
	}
	return nil
}

func debugIDSuffix(cfg *ProjectConfig) string {
	if cfg != nil && cfg.Android != nil && cfg.Android.DebugIDSuffix != nil {
		return *cfg.Android.DebugIDSuffix
	}
	return ".dev"
}

func writeAndroidGradle(dir string, bc *BuildContext, modules []string) error {
	appID, err := androidAppID(bc.Identifier)
	if err != nil {
		return err
	}
	if err := checkIDSuffix(bc.cfg); err != nil {
		return err
	}
	src, err := template.ReadFile(template.MobileGradle)
	if err != nil {
		return err
	}
	tpl, err := texttemplate.New("scorix.gradle").Parse(src)
	if err != nil {
		return err
	}
	var out strings.Builder
	err = tpl.Execute(&out, map[string]any{
		"AppID":       appID,
		"Label":       groovyString(bc.ProductName),
		"Version":     groovyString(bc.Version),
		"VersionCode": androidVersionCode(bc.Version),
		"DebugSuffix": groovyString(debugIDSuffix(bc.cfg)),
		"Modules":     modules,
	})
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, ".scorix", "scorix.gradle"), []byte(out.String()), 0o644)
}

var schemeRe = regexp.MustCompile(`^[a-z][a-z0-9+.-]*$`)

type androidComponent struct {
	Name    string `xml:"http://schemas.android.com/apk/res/android name,attr"`
	Filters []struct {
		Actions    []androidName `xml:"action"`
		Categories []androidName `xml:"category"`
	} `xml:"intent-filter"`
}

type androidName struct {
	Name string `xml:"http://schemas.android.com/apk/res/android name,attr"`
}

func launcherComponent(manifest string) (tag, name string, err error) {
	b, err := os.ReadFile(manifest)
	if err != nil {
		return "", "", err
	}
	var m struct {
		Activities []androidComponent `xml:"application>activity"`
		Aliases    []androidComponent `xml:"application>activity-alias"`
	}
	if err := xml.Unmarshal(b, &m); err != nil {
		return "", "", fmt.Errorf("%s: %w", manifest, err)
	}
	for _, g := range []struct {
		tag  string
		list []androidComponent
	}{{"activity", m.Activities}, {"activity-alias", m.Aliases}} {
		for _, c := range g.list {
			for _, f := range c.Filters {
				if slices.Contains(f.Actions, androidName{"android.intent.action.MAIN"}) &&
					slices.Contains(f.Categories, androidName{"android.intent.category.LAUNCHER"}) {
					return g.tag, c.Name, nil
				}
			}
		}
	}
	return "", "", fmt.Errorf("%s declares no launcher activity for links to open", manifest)
}

func writeAndroidManifest(dir string, bc *BuildContext) error {
	meta, err := loadAppMetadata(bc.Root)
	if err != nil {
		return err
	}
	for _, s := range meta.App.Protocols {
		if !schemeRe.MatchString(s) {
			return UsageError(fmt.Errorf("app.protocols %q: Android needs a lowercase scheme of letters, digits, + . or -", s))
		}
		if s == "http" || s == "https" {
			return UsageError(fmt.Errorf("app.protocols %q: a web scheme would claim every link; use the app's own scheme", s))
		}
	}
	data := map[string]any{"Schemes": meta.App.Protocols}
	links, err := androidDeepLinks(bc.cfg)
	if err != nil {
		return err
	}
	shortcuts, err := androidShortcuts(bc.cfg)
	if err != nil {
		return err
	}
	data["DeepLinks"], data["Shortcuts"] = links, len(shortcuts) > 0
	if len(meta.App.Protocols) > 0 || len(links) > 0 || len(shortcuts) > 0 {
		tag, name, err := launcherComponent(filepath.Join(dir, "app", "src", "main", "AndroidManifest.xml"))
		if err != nil {
			return err
		}
		data["Tag"], data["Launcher"] = tag, name
		if err := writeAndroidShortcuts(dir, meta.App.Identifier, debugIDSuffix(bc.cfg), name, shortcuts); err != nil {
			return err
		}
	} else if err := writeAndroidShortcuts(dir, "", "", "", nil); err != nil {
		return err
	}
	mods, err := appModules(bc.Root, bc.cfg)
	if err != nil {
		return err
	}
	src, err := template.ReadFile(template.MobileManifest)
	if err != nil {
		return err
	}
	tpl, err := texttemplate.New("AndroidManifest.xml").Parse(src)
	if err != nil {
		return err
	}
	var out strings.Builder
	widgets, err := androidWidgets(bc.Root, bc.cfg, mods["widget"])
	if err != nil {
		return err
	}
	if err := writeAndroidWidgets(dir, widgets); err != nil {
		return err
	}
	data["Widgets"] = widgets
	if data["Permissions"], err = androidPermissions(bc.cfg); err != nil {
		return err
	}
	if _, err := androidManifestCheck(bc.cfg); err != nil {
		return err
	}
	if bc.cfg != nil && bc.cfg.Android != nil && bc.cfg.Android.BackgroundRefresh {
		if !mods["notification"] && !mods["widget"] {
			return UsageError(fmt.Errorf("android.background_refresh redraws widgets and re-arms notifications, but neither the widget nor the notification module is on"))
		}
		data["BackgroundRefresh"] = true
	}
	if bc.cfg != nil && bc.cfg.Android != nil && bc.cfg.Android.MediaPlaybackRequiresUserGesture != nil && !*bc.cfg.Android.MediaPlaybackRequiresUserGesture {
		data["MediaAutoplay"] = true
	}
	if err := tpl.Execute(&out, data); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, ".scorix", "AndroidManifest.xml"), []byte(out.String()), 0o644); err != nil {
		return err
	}
	printAssetLinksHint(meta.App.Identifier, links)
	return nil
}

func groovyString(s string) string {
	return strings.NewReplacer(`\`, `\\`, `'`, `\'`, "\n", `\n`, "\r", `\r`, "\t", `\t`).Replace(s)
}

func findAndroidSDK() (string, error) {
	cands := []string{os.Getenv("ANDROID_HOME"), os.Getenv("ANDROID_SDK_ROOT")}
	if home, err := os.UserHomeDir(); err == nil {
		switch runtime.GOOS {
		case "darwin":
			cands = append(cands, filepath.Join(home, "Library", "Android", "sdk"))
		case "windows":
			cands = append(cands, filepath.Join(os.Getenv("LOCALAPPDATA"), "Android", "Sdk"))
		default:
			cands = append(cands, filepath.Join(home, "Android", "Sdk"))
		}
	}
	if p := firstExisting(cands...); p != "" {
		return p, nil
	}
	return "", exitErrorf(ExitMissing, "missing_prerequisite", "Android SDK not found - install it (Android Studio or cmdline-tools) and set ANDROID_HOME")
}

func findAndroidNDK(sdk string) (string, error) {
	for _, env := range []string{"ANDROID_NDK_HOME", "ANDROID_NDK_ROOT"} {
		if p := os.Getenv(env); p != "" && fileExists(filepath.Join(p, "toolchains", "llvm")) {
			return p, nil
		}
	}
	if p := newestNDK(filepath.Join(sdk, "ndk")); p != "" {
		return p, nil
	}
	return "", exitErrorf(ExitMissing, "missing_prerequisite", "Android NDK not found in %s - `sdkmanager \"ndk;27.2.12479018\"` or set ANDROID_NDK_HOME", filepath.Join(sdk, "ndk"))
}

func newestNDK(dir string) string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	var vers []string
	for _, e := range entries {
		if e.IsDir() && fileExists(filepath.Join(dir, e.Name(), "toolchains", "llvm")) {
			vers = append(vers, e.Name())
		}
	}
	if len(vers) == 0 {
		return ""
	}
	sort.Slice(vers, func(i, j int) bool { return versionLess(vers[i], vers[j]) })
	return filepath.Join(dir, vers[len(vers)-1])
}

func versionLess(a, b string) bool {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(pa) && i < len(pb); i++ {
		na, ea := strconv.Atoi(pa[i])
		nb, eb := strconv.Atoi(pb[i])
		if ea != nil || eb != nil {
			if pa[i] != pb[i] {
				return pa[i] < pb[i]
			}
			continue
		}
		if na != nb {
			return na < nb
		}
	}
	return len(pa) < len(pb)
}

func ndkClang(ndk string, abi androidABI) (string, error) {
	host := map[string]string{"linux": "linux-x86_64", "darwin": "darwin-x86_64", "windows": "windows-x86_64"}[runtime.GOOS]
	if host == "" {
		return "", fmt.Errorf("the Android NDK has no toolchain for %s", runtime.GOOS)
	}
	name := fmt.Sprintf("%s%d-clang", abi.Triple, androidMinSDK)
	if runtime.GOOS == "windows" {
		name += ".cmd"
	}
	p := filepath.Join(ndk, "toolchains", "llvm", "prebuilt", host, "bin", name)
	if !fileExists(p) {
		return "", exitErrorf(ExitMissing, "missing_prerequisite", "NDK compiler %s not found - the NDK at %s is incomplete or too old", name, ndk)
	}
	return p, nil
}

func findADB() (string, error) {
	if sdk, err := findAndroidSDK(); err == nil {
		name := "adb"
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		if p := filepath.Join(sdk, "platform-tools", name); fileExists(p) {
			return p, nil
		}
	}
	if p, err := exec.LookPath("adb"); err == nil {
		return p, nil
	}
	return "", exitErrorf(ExitMissing, "missing_prerequisite", "adb not found - install the SDK platform-tools")
}

func scorixModuleDir(ctx context.Context, root string) (string, error) {
	cmd := exec.CommandContext(ctx, "go", "list", "-m", "-f", "{{.Dir}}", scorixModule)
	cmd.Dir = root
	var stderr strings.Builder
	cmd.Stderr = &stderr
	b, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("locate %s from go.mod: %w", scorixModule, toolchainError(err, stderr.String()))
	}
	dir := strings.TrimSpace(string(b))
	if dir == "" {
		return "", fmt.Errorf("%s is not downloaded yet - run `go mod download` in %s", scorixModule, root)
	}
	return dir, nil
}

func copySourceTree(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && path != src {
			switch d.Name() {
			case "build", ".gradle", ".kotlin", ".cxx":
				return filepath.SkipDir
			}
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		return copyFile(path, target)
	})
}
