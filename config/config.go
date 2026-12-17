package config

import (
	"io/fs"

	"github.com/go-playground/validator/v10"
	"github.com/tradalab/scorix/logger"
)

type Config struct {
	// Identifier is SEALED (no `env` tag): it keys the data dir + OS keychain, so a
	// runtime change would point the app at another app's data/secrets.
	App struct {
		Name           string `yaml:"name" json:"name" env:""`
		Version        string `yaml:"version" json:"version" env:""`
		Identifier     string `yaml:"identifier" json:"identifier"`
		SingleInstance bool   `yaml:"single_instance" json:"single_instance"`
		// Icon (.ico) is used for the native window title bar; see the Windows driver.
		Icon      string   `yaml:"icon" json:"icon"`
		Protocols []string `yaml:"protocols" json:"protocols"`   // custom URL schemes, e.g. [myapp]
		FileTypes []string `yaml:"file_types" json:"file_types"` // extensions opened with the app, e.g. [".rdm"]
	} `yaml:"app" json:"app"`

	Dev struct {
		HotReload bool `yaml:"hot_reload" json:"hot_reload" env:""`
		Port      int  `yaml:"port" json:"port" env:"" validate:"omitempty,gte=0,lte=65535"`
	} `yaml:"dev" json:"dev"`

	// Mode is advisory only (SEALED); the real backend is chosen by entrypoint
	// (Run vs RunWeb), no code branches on it.
	Mode string `yaml:"mode" json:"mode" validate:"omitempty,oneof=app web"` // app, web

	Web struct {
		Host string `yaml:"host" json:"host" env:""`
		Port int    `yaml:"port" json:"port" env:"" validate:"omitempty,gte=0,lte=65535"`
	} `yaml:"web" json:"web"`

	Window   WindowConfig  `yaml:"window" json:"window"`
	Logger   LoggerConfig  `yaml:"logger" json:"logger"`
	Security SandboxConfig `yaml:"security" json:"security"`

	// SEALED like security: a runtime overlay must not open what the build kept shut.
	MCP MCPConfig `yaml:"mcp" json:"mcp"`
	// Sealed, like MCP.
	CLI CLIConfig `yaml:"cli" json:"cli"`

	// Values are free-form so each module package defines its own shape.
	Modules map[string]any `yaml:"modules" json:"modules"`

	Raw map[string]any `yaml:",inline" json:",inline"`

	AssetFs     fs.FS  `json:"-" yaml:"-"`
	AssetFsPath string `json:"-" yaml:"-"`
	path        string
}

type WindowConfig struct {
	Title         string `yaml:"title" json:"title" env:""`
	Width         int    `yaml:"width" json:"width" env:""`
	Height        int    `yaml:"height" json:"height" env:""`
	MinWidth      int    `yaml:"min_width" json:"min_width"`
	MinHeight     int    `yaml:"min_height" json:"min_height"`
	MaxWidth      int    `yaml:"max_width" json:"max_width"`
	MaxHeight     int    `yaml:"max_height" json:"max_height"`
	Resizable     bool   `yaml:"resizable" json:"resizable"`
	Frameless     bool   `yaml:"frameless" json:"frameless"`
	AlwaysOnTop   bool   `yaml:"always_on_top" json:"always_on_top"`
	Debug         bool   `yaml:"debug" json:"debug" env:""`
	HideOnClose   bool   `yaml:"hide_on_close" json:"hide_on_close" env:""`
	FileDrop      bool   `yaml:"file_drop" json:"file_drop"`
	RememberState bool   `yaml:"remember_state" json:"remember_state"`
	Secure        bool   `yaml:"secure" json:"secure"`
	Theme         string `yaml:"theme" json:"theme" validate:"omitempty,oneof=system dark light"`
	Backdrop      string `yaml:"backdrop" json:"backdrop" validate:"omitempty,oneof=mica acrylic tabbed none"`
}

type MCPConfig struct {
	// The user must still turn MCP on inside the app.
	Enabled bool `yaml:"enabled" json:"enabled"`
}

type CLIConfig struct {
	Enabled bool   `yaml:"enabled" json:"enabled"`
	Name    string `yaml:"name" json:"name"`
}

type LoggerConfig struct {
	Level   string `yaml:"level" json:"level" env:"" validate:"omitempty,oneof=debug info warn error"` // debug, info, warn, error
	Format  string `yaml:"format" json:"format" env:"" validate:"omitempty,oneof=console json"`        // console, json
	Output  string `yaml:"output" json:"output" env:"" validate:"omitempty,oneof=stdout file both"`    // stdout, file, both
	File    string `yaml:"file" json:"file" env:""`                                                    // logs/app.log
	MaxSize int    `yaml:"max_size" json:"max_size"`                                                   // MB
	MaxAge  int    `yaml:"max_age" json:"max_age"`                                                     // days
}

type Allowlist map[string]bool

// A window's own allowlist can only narrow security.allowlist, never widen it. The key
// is the window.Options.ID it was opened with; the main window is "main".
type WindowSandbox struct {
	Allowlist Allowlist `yaml:"allowlist" json:"allowlist"`
}

// SandboxConfig is entirely SEALED (no `env` tags): env/overlay must not loosen
// CSP or the capability allowlist (RCE/priv-esc vector). Changing it needs a
// rebuild with a new embedded manifest.
type SandboxConfig struct {
	CSP             string                   `yaml:"csp" json:"csp"`
	AllowRightClick bool                     `yaml:"allow_right_click" json:"allow_right_click"`
	StrictModules   bool                     `yaml:"strict_modules" json:"strict_modules"`
	WebviewSandbox  *bool                    `yaml:"webview_sandbox" json:"webview_sandbox"`
	Windows         map[string]WindowSandbox `yaml:"windows" json:"windows"`
	Allowlist       Allowlist                `yaml:"allowlist" json:"allowlist"`
	Lock            *LockConfig              `yaml:"lock" json:"lock"`
	RevealSecrets   bool                     `yaml:"reveal_secrets" json:"reveal_secrets"`
}

// LockConfig locks the app after Idle, a Go duration such as "5m", and on return from the
// background when OnResume; Method os also takes the device PIN, biometric does not.
type LockConfig struct {
	Idle     string `yaml:"idle" json:"idle"`
	OnResume bool   `yaml:"on_resume" json:"on_resume"`
	Method   string `yaml:"method" json:"method" validate:"omitempty,oneof=biometric os"`
}

func (c *Config) Validate() error {
	v := validator.New()
	if err := v.Struct(c); err != nil {
		return err
	}
	logger.Info("config validated")
	return nil
}

func (c *Config) GetString(key, def string) string {
	if v, ok := c.Raw[key]; ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return def
}
