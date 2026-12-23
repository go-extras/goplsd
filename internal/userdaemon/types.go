package userdaemon

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

const (
	stateName        = "installation.json"
	schemaVersion    = 1
	maxState         = 1 << 20
	operationTimeout = 60 * time.Second
)

// Options selects user-owned paths. Empty paths use the current user's standard
// configuration/cache directories; a service manager is never required by serve.
type Options struct {
	InstallDir    string
	ServiceDir    string
	RuntimeDir    string
	ConfigDir     string
	Executable    string
	Backend       string
	Manifest      string
	Engine        bool
	SharePackages bool
	Go            string
	Login         bool
	Environment   []string
	// DisableArtifactStore overrides the stored setting when present.
	DisableArtifactStore *bool
}

// Snapshot identifies the runtime in versions/<ID>. Paths are derived from the
// ID, which covers the daemon and the selected semantic runtime.
type Snapshot struct {
	ID             string `json:"id"`
	DaemonSHA256   string `json:"daemonSHA256"`
	BackendSHA256  string `json:"backendSHA256"`
	ManifestSHA256 string `json:"manifestSHA256"`
	Version        string `json:"version"`
}

// Embedded versions reserve a digest pair in the existing snapshot schema.
// Earlier daemons validate all retained snapshots, including the inactive
// version after rollback. They must still be able to read a native installation
// that retains an engine version in its history.
var (
	engineBackendDigest        = hash([]byte("goplsd embedded engine"))
	engineManifestDigest       = hash([]byte("goplsd embedded engine without package sharing"))
	sharedEngineManifestDigest = hash([]byte("goplsd embedded engine with package sharing"))
)

func (s Snapshot) embedded() bool { return s.BackendSHA256 == engineBackendDigest }

func (s Snapshot) sharePackages() bool {
	return s.embedded() && s.ManifestSHA256 == sharedEngineManifestDigest
}

func (s Snapshot) identity() string {
	return hash([]byte(s.DaemonSHA256 + "\n" + s.BackendSHA256 + "\n" + s.ManifestSHA256))
}

type installation struct {
	Schema              int        `json:"schemaVersion"`
	Owner               string     `json:"owner"`
	Platform            string     `json:"platform"`
	Label               string     `json:"label"`
	ServiceDir          string     `json:"serviceDir"`
	RuntimeDir          string     `json:"runtimeDir"`
	ConfigDir           string     `json:"configDir"`
	Go                  string     `json:"go"`
	Environment         []string   `json:"environment"`
	Login               bool       `json:"login"`
	Active              Snapshot   `json:"active"`
	Previous            *Snapshot  `json:"previous,omitempty"`
	PreviousGo          string     `json:"previousGo,omitempty"`
	PreviousEnvironment []string   `json:"previousEnvironment,omitempty"`
	Versions            []Snapshot `json:"versions"`
}

// Status reports manager registration and authenticated broker readiness as
// separate facts. Ready never follows merely from an installed/loaded job.
type Status struct {
	SchemaVersion int    `json:"schemaVersion"`
	Installed     bool   `json:"installed"`
	Platform      string `json:"platform"`
	Label         string `json:"label,omitempty"`
	Domain        string `json:"domain,omitempty"`
	Definition    string `json:"definition,omitempty"`
	Loaded        bool   `json:"loaded"`
	Ready         bool   `json:"ready"`
	Login         bool   `json:"login"`
	Version       string `json:"version,omitempty"`
	Executable    string `json:"executable,omitempty"`
	Engine        bool   `json:"engine,omitempty"`
	SharePackages bool   `json:"sharePackages,omitempty"`
	Go            string `json:"go,omitempty"`
	RuntimeDir    string `json:"runtimeDir,omitempty"`
	ConfigDir     string `json:"configDir,omitempty"`
	Previous      string `json:"previous,omitempty"`
	Recovery      string `json:"recovery,omitempty"`
	ManagerError  string `json:"managerError,omitempty"`
	// Access says which Go cache the running service cannot read.
	Access string `json:"access,omitempty"`
}

// Manager is scoped to one installation. Operations serialize with a private
// cross-process lock; native service tools receive argv directly, never a shell.
type Manager struct {
	options  Options
	runner   func(context.Context, string, ...string) ([]byte, error)
	probe    func(context.Context, string) error
	shutdown func(context.Context, string) error
	qualify  func(context.Context, Options) (Snapshot, error)
	capture  func(context.Context, string, []string) ([]string, error)
	// ownDigest identifies the running program among the versions to install.
	ownDigest func(context.Context) (string, error)
}

func New(options Options) (*Manager, error) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" && runtime.GOOS != "windows" {
		return nil, errors.New("per-user services support Linux, macOS and Windows")
	}
	config, err := os.UserConfigDir()
	if err != nil {
		return nil, err
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return nil, err
	}
	if options.InstallDir == "" {
		options.InstallDir = filepath.Join(config, "goplsd", "installation")
	}
	if options.ConfigDir == "" {
		options.ConfigDir = filepath.Join(config, "goplsd")
	}
	if options.RuntimeDir == "" {
		options.RuntimeDir = filepath.Join(cache, "goplsd", "run")
	}
	if options.ServiceDir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		switch runtime.GOOS {
		case "linux":
			options.ServiceDir = filepath.Join(config, "systemd", "user")
		case "darwin":
			options.ServiceDir = filepath.Join(home, "Library", "LaunchAgents")
		case "windows":
			options.ServiceDir = filepath.Join(options.InstallDir, "service")
		}
	}
	for _, path := range []*string{&options.InstallDir, &options.ServiceDir, &options.RuntimeDir, &options.ConfigDir} {
		if !filepath.IsAbs(*path) {
			return nil, errors.New("installation paths must be absolute")
		}
		*path = filepath.Clean(*path)
		if strings.ContainsAny(*path, "\x00\r\n") {
			return nil, errors.New("installation paths contain control characters")
		}
	}
	m := &Manager{options: options, runner: runCommand, qualify: qualifySnapshot, capture: CaptureGoEnvironment}
	m.ownDigest = func(ctx context.Context) (string, error) {
		path, err := os.Executable()
		if err != nil {
			return "", err
		}
		return digestFile(ctx, path)
	}
	m.probe = func(ctx context.Context, runtimeDir string) error { return probeBroker(ctx, runtimeDir, m.label()) }
	m.shutdown = func(ctx context.Context, runtimeDir string) error { return shutdownBroker(ctx, runtimeDir, m.label()) }
	return m, nil
}

func hash(data []byte) string { sum := sha256.Sum256(data); return hex.EncodeToString(sum[:]) }

func validDigest(value string) bool {
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == sha256.Size && strings.ToLower(value) == value
}

func (m *Manager) label() string {
	return "org.go-extras.goplsd." + hash([]byte(m.options.InstallDir))[:16]
}
func (m *Manager) binary(s Snapshot, name string) string {
	if runtime.GOOS == "windows" && name != "backend.json" {
		name += ".exe"
	}
	return filepath.Join(m.options.InstallDir, "versions", s.ID, name)
}

// CapturedEnvironment records only documented launcher/cache variables. Secret
// tokens and arbitrary interactive-shell variables are not persisted.
func CapturedEnvironment(environ []string) []string {
	allowed := []string{"PATH", "HOME", "USERPROFILE", "LOCALAPPDATA", "APPDATA", "TMPDIR", "TMP", "TEMP", "SYSTEMROOT", "WINDIR", "GOPATH", "GOCACHE", "GOMODCACHE", "LANG", "LC_ALL"}
	values := make(map[string]string)
	for _, item := range environ {
		key, value, ok := strings.Cut(item, "=")
		if runtime.GOOS == "windows" {
			key = strings.ToUpper(key)
		}
		if ok && slices.Contains(allowed, key) && !strings.ContainsRune(value, '\x00') {
			values[key] = value
		}
	}
	result := make([]string, 0, len(values))
	for key, value := range values {
		result = append(result, key+"="+value)
	}
	slices.Sort(result)
	return result
}

func runCommand(ctx context.Context, name string, args ...string) ([]byte, error) {
	path, err := exec.LookPath(name)
	if err != nil {
		return nil, fmt.Errorf("user-service manager %s is unavailable; use goplsd serve: %w", name, err)
	}
	// #nosec G204 G702 -- Fixed OS service-manager names and validated argv are
	// invoked directly; no shell interprets paths, labels, or user arguments.
	command := exec.CommandContext(ctx, path, args...)
	command.WaitDelay = 2 * time.Second
	output := &boundedOutput{}
	command.Stdout, command.Stderr = output, output
	err = command.Run()
	if name == "schtasks.exe" {
		output.data = decodeTaskOutput(output.data)
	}
	if err != nil {
		return output.data, fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(output.data)))
	}
	return output.data, nil
}

// schtasks imports task definitions as Unicode XML. Match the UTF-16
// declaration with a little-endian BOM so non-ASCII paths survive import.
func encodeTaskDefinition(text string) []byte {
	units := utf16.Encode([]rune(text))
	data := make([]byte, 2, 2+2*len(units))
	data[0], data[1] = 0xff, 0xfe
	for _, unit := range units {
		data = binary.LittleEndian.AppendUint16(data, unit)
	}
	return data
}

func decodeTaskOutput(data []byte) []byte {
	if len(data) < 4 {
		return data
	}
	littleEndian := data[0] == 0xff && data[1] == 0xfe || data[0] == '<' && data[1] == 0
	bigEndian := data[0] == 0xfe && data[1] == 0xff
	if !littleEndian && !bigEndian {
		return normalizeTaskDeclaration(data)
	}
	if data[0] == 0xff || data[0] == 0xfe {
		data = data[2:]
	}
	if len(data)%2 != 0 {
		return data
	}
	units := make([]uint16, len(data)/2)
	for i := range units {
		if littleEndian {
			units[i] = uint16(data[2*i]) | uint16(data[2*i+1])<<8
		} else {
			units[i] = uint16(data[2*i])<<8 | uint16(data[2*i+1])
		}
	}
	return normalizeTaskDeclaration([]byte(string(utf16.Decode(units))))
}

func normalizeTaskDeclaration(data []byte) []byte {
	// schtasks /Query may emit UTF-8 bytes while retaining the registered
	// UTF-16 XML declaration. Normalize only that declaration after validating
	// the bytes; task fields and unsupported encodings remain untouched.
	if !utf8.Valid(data) {
		return data
	}
	text := string(data)
	if !strings.HasPrefix(strings.TrimPrefix(text, "\ufeff"), "<?xml ") {
		return data
	}
	declaration, rest, ok := strings.Cut(text, "?>")
	if !ok {
		return data
	}
	declaration = strings.Replace(declaration, ` encoding="UTF-16"`, ` encoding="UTF-8"`, 1)
	declaration = strings.Replace(declaration, ` encoding="utf-16"`, ` encoding="UTF-8"`, 1)
	return []byte(declaration + "?>" + rest)
}

type boundedOutput struct{ data []byte }

func (b *boundedOutput) Write(p []byte) (int, error) {
	if len(b.data)+len(p) > maxState {
		return 0, errors.New("service-manager output exceeds limit")
	}
	b.data = append(b.data, p...)
	return len(p), nil
}
