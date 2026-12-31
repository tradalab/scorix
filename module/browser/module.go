// Package browser opens URLs in the OS browser over IPC.
package browser

import (
	"context"
	"encoding/json"
	"fmt"
	neturl "net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/logger"
	"github.com/tradalab/scorix/module"
	"github.com/tradalab/scorix/scope"
)

// Allow-list for OpenUrl; file://, javascript:, custom protocols are an RCE/local-file surface.
var allowedSchemes = map[string]bool{
	"http":   true,
	"https":  true,
	"mailto": true,
}

type BrowserModule struct {
	paths  scope.Paths
	reveal func(string) error
	open   func(string) error
}

func New() *BrowserModule {
	return &BrowserModule{reveal: reveal, open: openPath}
}

func (m *BrowserModule) Name() string    { return "browser" }
func (m *BrowserModule) Version() string { return "1.0.0" }

func (m *BrowserModule) OnLoad(ctx *module.Context) error {
	logger.Info(fmt.Sprintf("[browser] loading (v%s)", m.Version()))
	var cfg Config
	if err := ctx.Decode(&cfg); err != nil {
		return fmt.Errorf("decode config: %w", err)
	}
	paths, err := scope.NewPaths("modules.browser.paths", cfg.Paths, ctx.DataDir)
	if err != nil {
		return err
	}
	m.paths = paths
	logger.Info("[browser] " + paths.String())

	module.Expose(m, "OpenUrl", ctx.IPC, module.AtDevice())
	module.Expose(m, "RevealPath", ctx.IPC, module.AtDevice())
	module.Expose(m, "OpenPath", ctx.IPC, module.AtDevice())

	return nil
}

type OpenUrlRequest struct {
	URL string `json:"url"`
	// InApp opens a Custom Tab over the app on Android; elsewhere it changes nothing.
	InApp bool `json:"inApp,omitempty"`
}

// Pages may also send the url as a bare string.
func (r *OpenUrlRequest) UnmarshalJSON(b []byte) error {
	if err := json.Unmarshal(b, &r.URL); err == nil {
		return nil
	}
	type plain OpenUrlRequest
	return json.Unmarshal(b, (*plain)(r))
}

// JS: scorix.invoke("mod:browser:OpenUrl", { url: "https://example.com" })
func (m *BrowserModule) OpenUrl(ctx context.Context, req OpenUrlRequest) error {
	if req.InApp {
		return OpenInApp(ctx, req.URL)
	}
	return OpenExternal(ctx, req.URL)
}

// OpenExternal hands url to the OS's default handler when it is absolute http, https or
// mailto, and refuses anything else, since a file: or app-specific scheme can launch code.
func OpenExternal(ctx context.Context, url string) error {
	if err := checkURL(url); err != nil {
		return err
	}
	return openURL(ctx, url)
}

// OpenInApp is OpenExternal in a Custom Tab over the app on Android, so a sign-in page returns
// to it without leaving; the default browser opens it when it offers no Custom Tab.
func OpenInApp(ctx context.Context, url string) error {
	if err := checkURL(url); err != nil {
		return err
	}
	return openInApp(ctx, url)
}

func checkURL(url string) error {
	if url == "" {
		return fmt.Errorf("url is empty")
	}
	parsed, err := neturl.Parse(url)
	if err != nil {
		return fmt.Errorf("invalid url: %w", err)
	}
	if !parsed.IsAbs() {
		return fmt.Errorf("url must be absolute with an allowed scheme (http, https, mailto)")
	}
	if !allowedSchemes[parsed.Scheme] {
		return fmt.Errorf("url scheme %q is not allowed (only http, https, mailto)", parsed.Scheme)
	}
	return nil
}

func (m *BrowserModule) Capability() string { return "browser" }

func (m *BrowserModule) Permissions() module.PermissionSet {
	return module.PermissionSet{
		Atoms: []module.Permission{"browser"},
		Sets:  map[module.Permission][]module.Permission{"shell": {"browser"}},
	}
}

type PathRequest struct {
	Path string `json:"path"`
}

func (m *BrowserModule) RevealPath(_ context.Context, req PathRequest) error {
	clean, err := m.scopedPath(req.Path)
	if err != nil {
		return err
	}
	if m.reveal == nil {
		return reveal(clean)
	}
	return m.reveal(clean)
}

func (m *BrowserModule) OpenPath(_ context.Context, req PathRequest) error {
	clean, err := m.scopedPath(req.Path)
	if err != nil {
		return err
	}
	if err := refuseLaunch(clean); err != nil {
		return err
	}
	if m.open == nil {
		return openPath(clean)
	}
	return m.open(clean)
}

func (m *BrowserModule) scopedPath(p string) (string, error) {
	clean, err := validateLocalPath(p)
	if err != nil {
		return "", err
	}
	if err := m.paths.Admits(clean); err != nil {
		return "", err
	}
	return clean, nil
}

func validateLocalPath(p string) (string, error) {
	clean := filepath.Clean(strings.TrimSpace(p))
	if clean == "" || clean == "." || !filepath.IsAbs(clean) {
		return "", fault.New("invalid_path", "path must be absolute")
	}
	if runtime.GOOS == "windows" && strings.HasPrefix(clean, `\\`) {
		return "", fault.New("invalid_path", "UNC paths are not allowed")
	}
	if _, err := os.Lstat(clean); err != nil {
		return "", fault.Wrap(fault.CodeNotFound, err)
	}
	return clean, nil
}
