package userdaemon

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/go-extras/goplsd/internal/localipc"
)

func definitionPath(state installation) string {
	extension := ".service"
	if runtime.GOOS == "darwin" {
		extension = ".plist"
	}
	if runtime.GOOS == "windows" {
		extension = ".xml"
	}
	return filepath.Join(state.ServiceDir, state.Label+extension)
}

func domain(state installation) string {
	switch runtime.GOOS {
	case "darwin":
		return "gui/" + state.Owner
	case "linux":
		return "systemd --user"
	default:
		return "Task Scheduler / InteractiveToken / " + state.Owner
	}
}

// definitionRevision counts the changes to the service definition. A daemon
// refuses to run under a definition that it would not write itself, so a
// rollback has to restore the form that the older version knows. Each version
// directory records its revision. Versions without a record know revision 1.
//
// Revision 2 asks launchd and Task Scheduler for the priority of an ordinary
// program. Their defaults throttle a service, although an agent or an editor
// waits for each answer.
//
// Revision 3 changes only macOS. launchd starts the launcher there, and that
// starts the active version.
const (
	definitionRevision     = 3
	definitionRevisionName = "definition-revision"
	launcherRevision       = 3
)

func (m *Manager) definitionRevision(snapshot Snapshot) int {
	data, err := readPrivate(filepath.Join(m.options.InstallDir, "versions", snapshot.ID, definitionRevisionName), 16)
	if err != nil {
		return 1
	}
	revision, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		return 1
	}
	return revision
}

// launched reports whether a launcher starts the active version.
func (m *Manager) launched(state installation) bool {
	return runtime.GOOS == "darwin" && m.definitionRevision(state.Active) >= launcherRevision
}

// launcher returns the version that the service manager starts. macOS asks the
// user whether a program may read files on another volume, and it remembers the
// answer for the exact file. It attributes the reads of a child process to the
// program that launchd started. So the oldest version that can launch another
// one stays the launcher, and an update does not bring the question back.
func (m *Manager) launcher(state installation) Snapshot {
	if m.launched(state) {
		for _, snapshot := range state.Versions {
			if m.definitionRevision(snapshot) >= launcherRevision {
				return snapshot
			}
		}
	}
	return state.Active
}

// verifyInstalled checks all programs that a start of the service needs.
func (m *Manager) verifyInstalled(ctx context.Context, state installation) error {
	if err := m.verifySnapshot(ctx, state.Active); err != nil {
		return err
	}
	if launcher := m.launcher(state); launcher != state.Active {
		return m.verifySnapshot(ctx, launcher)
	}
	return nil
}

func (m *Manager) render(state installation) []byte {
	executable := m.binary(state.Active, "goplsd")
	args := []string{executable, "daemon", "run", "--install-dir", m.options.InstallDir}
	if m.launched(state) {
		args = append([]string{m.binary(m.launcher(state), "goplsd"), "daemon", launchOperation}, args...)
	}
	switch runtime.GOOS {
	case "linux":
		quoted := make([]string, len(args))
		for i, arg := range args {
			quoted[i] = unitQuote(arg)
		}
		return []byte("# goplsd owned installation: " + m.label() + "\n[Unit]\nDescription=goplsd private user service\nStartLimitIntervalSec=60\nStartLimitBurst=3\n\n[Service]\nType=exec\nExecStart=" + strings.Join(quoted, " ") + "\nRestart=on-failure\nRestartSec=5\nTimeoutStopSec=50\nKillMode=mixed\nUMask=0077\nStandardOutput=journal\nStandardError=journal\n\n[Install]\nWantedBy=default.target\n")
	case "darwin":
		var arguments strings.Builder
		for _, arg := range args {
			arguments.WriteString("<string>" + xmlText(arg) + "</string>")
		}
		priority := ""
		if m.definitionRevision(state.Active) >= 2 {
			priority = "<key>ProcessType</key><string>Interactive</string>\n"
		}
		return []byte("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<!DOCTYPE plist PUBLIC \"-//Apple//DTD PLIST 1.0//EN\" \"http://www.apple.com/DTDs/PropertyList-1.0.dtd\">\n<plist version=\"1.0\"><dict>\n<key>Label</key><string>" + xmlText(state.Label) + "</string>\n<key>ProgramArguments</key><array>" + arguments.String() + "</array>\n" + priority + "<key>RunAtLoad</key><true/>\n<key>KeepAlive</key><dict><key>SuccessfulExit</key><false/></dict>\n<key>ThrottleInterval</key><integer>10</integer>\n<key>ExitTimeOut</key><integer>50</integer>\n<key>Umask</key><integer>63</integer>\n<key>StandardOutPath</key><string>" + xmlText(filepath.Join(m.options.InstallDir, "service.stdout.log")) + "</string>\n<key>StandardErrorPath</key><string>" + xmlText(filepath.Join(m.options.InstallDir, "service.stderr.log")) + "</string>\n</dict></plist>\n")
	default:
		triggers := ""
		if state.Login {
			triggers = "<Triggers><LogonTrigger><Enabled>true</Enabled><UserId>" + xmlText(state.Owner) + "</UserId></LogonTrigger></Triggers>"
		}
		priority := ""
		if m.definitionRevision(state.Active) >= 2 {
			priority = "<Priority>5</Priority>"
		}
		var arguments []string
		for _, arg := range args[1:] {
			arguments = append(arguments, windowsQuote(arg))
		}
		return encodeTaskDefinition("<?xml version=\"1.0\" encoding=\"UTF-16\"?>\n<Task version=\"1.2\" xmlns=\"http://schemas.microsoft.com/windows/2004/02/mit/task\"><RegistrationInfo><Description>goplsd owned installation " + xmlText(m.label()) + "</Description></RegistrationInfo>" + triggers + "<Principals><Principal id=\"Owner\"><UserId>" + xmlText(state.Owner) + "</UserId><LogonType>InteractiveToken</LogonType><RunLevel>LeastPrivilege</RunLevel></Principal></Principals><Settings><MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy><DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries><StopIfGoingOnBatteries>false</StopIfGoingOnBatteries><AllowHardTerminate>false</AllowHardTerminate><StartWhenAvailable>true</StartWhenAvailable><RunOnlyIfNetworkAvailable>false</RunOnlyIfNetworkAvailable><Enabled>true</Enabled><ExecutionTimeLimit>PT0S</ExecutionTimeLimit>" + priority + "<RestartOnFailure><Interval>PT1M</Interval><Count>3</Count></RestartOnFailure></Settings><Actions Context=\"Owner\"><Exec><Command>" + xmlText(executable) + "</Command><Arguments>" + xmlText(strings.Join(arguments, " ")) + "</Arguments></Exec></Actions></Task>\n")
	}
}

func xmlText(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", "\"", "&quot;", "'", "&apos;").Replace(s)
}
func unitQuote(s string) string {
	return "\"" + strings.NewReplacer("\\", "\\\\", "\"", "\\\"", "%", "%%", "$", "$$", "\t", "\\t").Replace(s) + "\""
}

// Windows command-line quoting follows CommandLineToArgvW/Go's child argv rules.
func windowsQuote(s string) string {
	var out strings.Builder
	out.WriteByte('"')
	slashes := 0
	for _, r := range s {
		if r == '\\' {
			slashes++
			continue
		}
		if r == '"' {
			out.WriteString(strings.Repeat("\\", 2*slashes+1))
			out.WriteRune(r)
		} else {
			out.WriteString(strings.Repeat("\\", slashes))
			out.WriteRune(r)
		}
		slashes = 0
	}
	out.WriteString(strings.Repeat("\\", 2*slashes))
	out.WriteByte('"')
	return out.String()
}

func (m *Manager) checkDefinition(state installation) error {
	data, err := readPrivate(definitionPath(state), maxState)
	if err != nil {
		return err
	}
	if !bytes.Equal(data, m.render(state)) {
		return errors.New("service definition differs from this installation; refusing to overwrite or remove it")
	}
	return nil
}

func (m *Manager) writeDefinition(state installation) error {
	return atomicPrivate(definitionPath(state), m.render(state))
}

func (m *Manager) register(ctx context.Context, state installation, replace bool) error {
	switch runtime.GOOS {
	case "linux":
		if _, err := m.runner(ctx, "systemctl", "--user", "link", definitionPath(state)); err != nil {
			return err
		}
		if _, err := m.runner(ctx, "systemctl", "--user", "daemon-reload"); err != nil {
			return err
		}
		if state.Login {
			_, err := m.runner(ctx, "systemctl", "--user", "enable", definitionPath(state))
			return err
		}
		return nil
	case "darwin":
		// launchd reads login plists at next login; explicit start bootstraps the
		// exact definition into the user's GUI domain without loading it now.
		_, err := m.runner(ctx, "launchctl", "print", domain(state))
		return err
	default:
		args := []string{"/Create", "/TN", state.Label, "/XML", definitionPath(state)}
		if replace {
			args = append(args, "/F")
		}
		_, err := m.runner(ctx, "schtasks.exe", args...)
		return err
	}
}

func (m *Manager) loaded(ctx context.Context, state installation) (bool, error) {
	switch runtime.GOOS {
	case "linux":
		data, err := m.runner(ctx, "systemctl", "--user", "show", state.Label+".service", "--property=FragmentPath", "--property=ActiveState", "--property=LoadState")
		if err != nil {
			return false, err
		}
		values := make(map[string]string)
		for line := range strings.SplitSeq(string(data), "\n") {
			key, value, ok := strings.Cut(line, "=")
			if ok {
				values[key] = value
			}
		}
		if fragment := values["FragmentPath"]; fragment != "" && !sameUnitDefinition(fragment, definitionPath(state)) {
			return false, errors.New("user manager has a conflicting unit definition")
		}
		return values["ActiveState"] == "active" || values["ActiveState"] == "activating", nil
	case "darwin":
		data, err := m.runner(ctx, "launchctl", "print", domain(state)+"/"+state.Label)
		if err != nil {
			// A missing job is expected; first establish that the user domain is
			// available so an absent GUI session is not mistaken for stopped.
			_, domainErr := m.runner(ctx, "launchctl", "print", domain(state))
			return false, domainErr
		}
		if !m.startsActive(string(data), state) {
			return false, errors.New("launchd label belongs to another executable")
		}
		return true, nil
	default:
		data, err := m.runner(ctx, "schtasks.exe", "/Query", "/TN", state.Label, "/XML")
		if err != nil {
			return false, err
		}
		if err := m.checkTask(data, state); err != nil {
			return false, err
		}
		return true, nil
	}
}

// startsActive finds the active version in the output of launchctl print. The
// launcher is one of the versions, too, so its path alone says nothing.
func (m *Manager) startsActive(job string, state installation) bool {
	executable := m.binary(state.Active, "goplsd")
	if !m.launched(state) {
		return strings.Contains(job, executable)
	}
	previous := ""
	for line := range strings.Lines(job) {
		line = strings.TrimSpace(line)
		if previous == launchOperation && line == executable {
			return true
		}
		previous = line
	}
	return false
}

// systemd may report the link created by "systemctl link" as FragmentPath.
func sameUnitDefinition(fragment, owned string) bool {
	if fragment == owned {
		return true
	}
	if !filepath.IsAbs(fragment) {
		return false
	}
	// #nosec G703 -- Resolve the reported path solely for comparison. It never
	// supplies executable arguments or a path to remove.
	actual, err := filepath.EvalSymlinks(fragment)
	if err != nil {
		return false
	}
	expected, err := filepath.EvalSymlinks(owned)
	return err == nil && actual == expected
}

func (m *Manager) checkTask(data []byte, state installation) error {
	var task struct {
		Description string `xml:"RegistrationInfo>Description"`
		Principals  []struct {
			Entries []struct {
				XMLName xml.Name
				ID      string `xml:"id,attr"`
				User    string `xml:"UserId"`
				Logon   string `xml:"LogonType"`
				Level   string `xml:"RunLevel"`
			} `xml:",any"`
		} `xml:"Principals"`
		Actions []struct {
			Context string `xml:"Context,attr"`
			Entries []struct {
				XMLName   xml.Name
				Command   string `xml:"Command"`
				Arguments string `xml:"Arguments"`
			} `xml:",any"`
		} `xml:"Actions"`
	}
	// The command runner normalizes the XML encoding before decoding.
	if err := xml.Unmarshal(data, &task); err != nil {
		return err
	}
	// Task Scheduler supports multiple sequential actions. An owned action
	// among additional actions or principals does not establish task ownership.
	if len(task.Principals) != 1 || len(task.Principals[0].Entries) != 1 || task.Principals[0].Entries[0].XMLName.Local != "Principal" {
		return errors.New("scheduled task differs from the owned installation: Principals")
	}
	if len(task.Actions) != 1 || len(task.Actions[0].Entries) != 1 || task.Actions[0].Entries[0].XMLName.Local != "Exec" {
		return errors.New("scheduled task differs from the owned installation: Actions")
	}
	principal, action := task.Principals[0].Entries[0], task.Actions[0].Entries[0]
	if principal.ID == "" || task.Actions[0].Context != principal.ID {
		return errors.New("scheduled task differs from the owned installation: Context")
	}
	wantArgs := strings.Join([]string{windowsQuote("daemon"), windowsQuote("run"), windowsQuote("--install-dir"), windowsQuote(m.options.InstallDir)}, " ")
	// Task Scheduler omits its default least-privilege run level on export.
	// The generated definition still specifies it explicitly.
	if principal.Level == "" {
		principal.Level = "LeastPrivilege"
	}
	for _, field := range []struct{ name, got, want string }{
		{"Description", task.Description, "goplsd owned installation " + m.label()},
		{"Command", action.Command, m.binary(state.Active, "goplsd")},
		{"Arguments", action.Arguments, wantArgs},
		{"UserId", principal.User, state.Owner},
		{"LogonType", principal.Logon, "InteractiveToken"},
		{"RunLevel", principal.Level, "LeastPrivilege"},
	} {
		if field.got != field.want {
			return fmt.Errorf("scheduled task differs from the owned installation: %s", field.name)
		}
	}
	return nil
}

func (m *Manager) start(ctx context.Context, state installation) error {
	if err := m.verifyInstalled(ctx, state); err != nil {
		return err
	}
	if err := m.checkDefinition(state); err != nil {
		return err
	}
	if err := m.allowStart(); err != nil {
		return err
	}
	loaded, err := m.loaded(ctx, state)
	if err != nil {
		return err
	}
	switch runtime.GOOS {
	case "linux":
		_, err = m.runner(ctx, "systemctl", "--user", "start", state.Label+".service")
	case "darwin":
		if loaded {
			_, err = m.runner(ctx, "launchctl", "kickstart", domain(state)+"/"+state.Label)
		} else {
			_, err = m.runner(ctx, "launchctl", "bootstrap", domain(state), definitionPath(state))
		}
	default:
		_, err = m.runner(ctx, "schtasks.exe", "/Run", "/TN", state.Label)
	}
	if err != nil {
		return err
	}
	return waitFor(ctx, func(ctx context.Context) error { return m.probe(ctx, state.RuntimeDir) })
}

func (m *Manager) stop(ctx context.Context, state installation) error {
	return m.stopKnown(ctx, state, nil)
}

func (m *Manager) stopKnown(ctx context.Context, state installation, alternate *installation) error {
	if err := m.checkDefinition(state); err != nil {
		if alternate == nil || m.checkDefinition(*alternate) != nil {
			return err
		}
	}
	loaded, err := m.loaded(ctx, state)
	if err != nil && alternate != nil {
		loaded, err = m.loaded(ctx, *alternate)
	}
	if err != nil {
		return err
	}
	if err := m.requestStop(); err != nil {
		return err
	}
	probeCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	ready := m.probe(probeCtx, state.RuntimeDir) == nil
	cancel()
	if ready {
		if err := m.shutdown(ctx, state.RuntimeDir); err != nil {
			return fmt.Errorf("graceful drain failed; installation retained: %w", err)
		}
	}
	switch runtime.GOOS {
	case "linux":
		_, err = m.runner(ctx, "systemctl", "--user", "stop", state.Label+".service")
	case "darwin":
		if loaded {
			_, err = m.runner(ctx, "launchctl", "bootout", domain(state)+"/"+state.Label)
		}
	case "windows":
		// Never taskkill a PID or hard-end a task. The authenticated broker
		// drains and exits; its owner pipe closes any backend children.
		// An unready task may still be shutting down. Confirm released locks
		// below instead of treating failed protocol access as process exit.
	}
	if err != nil {
		return err
	}
	return waitFor(ctx, func(probeCtx context.Context) error {
		if runtime.GOOS == "windows" && m.probe(probeCtx, state.RuntimeDir) == nil {
			if err := m.shutdown(ctx, state.RuntimeDir); err != nil {
				return err
			}
		}
		if err := stoppedLocks(state.RuntimeDir); err != nil {
			return err
		}
		lock, err := localipc.Lock(m.options.InstallDir, "run.lock")
		if err != nil {
			return err
		}
		return errors.Join(lock.Close(), m.jobRemoved(ctx, state))
	})
}

// jobRemoved fails while launchd still lists the job. launchctl bootout returns
// before that, and a start would take the old job for one of another version.
func (m *Manager) jobRemoved(ctx context.Context, state installation) error {
	if runtime.GOOS != "darwin" {
		return nil
	}
	if _, err := m.runner(ctx, "launchctl", "print", domain(state)+"/"+state.Label); err == nil {
		return errors.New("launchd has not removed the stopped service yet")
	}
	// The error means that there is no job only if launchd answers.
	_, err := m.runner(ctx, "launchctl", "print", domain(state))
	return err
}

func stoppedLocks(runtimeDir string) error {
	broker, err := localipc.Lock(runtimeDir, "broker.lock")
	if err != nil {
		return err
	}
	backends, err := localipc.Lock(runtimeDir, "backends.lock")
	if err != nil {
		return errors.Join(err, broker.Close())
	}
	return errors.Join(backends.Close(), broker.Close())
}

func (m *Manager) unregister(ctx context.Context, state installation) error {
	switch runtime.GOOS {
	case "linux":
		_, err := m.runner(ctx, "systemctl", "--user", "disable", state.Label+".service")
		return err
	case "darwin":
		return nil
	default:
		_, err := m.runner(ctx, "schtasks.exe", "/Delete", "/TN", state.Label, "/F")
		return err
	}
}

func (m *Manager) removeDefinition(state installation) error {
	if err := m.checkDefinition(state); err != nil {
		return err
	}
	// #nosec G703 -- Removes only a private, byte-for-byte verified definition
	// belonging to this exact installation; foreign files are retained.
	return os.Remove(definitionPath(state))
}

// DescribeDefinition is useful to inspect a job before starting it.
func (m *Manager) DescribeDefinition() (string, error) {
	state, err := m.load()
	if err != nil {
		return "", err
	}
	return strconv.Quote(definitionPath(state)) + " in " + domain(state), nil
}
