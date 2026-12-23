package dashboard

import (
	"cmp"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/watch"
)

const (
	severityCritical = "critical"
	severityWarning  = "warning"

	slowLoad = 30 * time.Second
)

// Warning says what is close to a limit or blocked, who is affected, and
// what the user can do about it.
type Warning struct {
	ID        string  `json:"id"`
	Severity  string  `json:"severity"`
	Title     string  `json:"title"`
	Detail    string  `json:"detail"`
	Action    string  `json:"action"`
	ProjectID string  `json:"projectId,omitempty"`
	ContextID string  `json:"contextId,omitempty"`
	Budget    *Budget `json:"budget,omitempty"`
}

func (v *View) warn(w Warning) { v.Warnings = append(v.Warnings, w) }

func (v *View) addWarnings(s *status) {
	v.warnSystemFiles(s)
	v.warnDaemonFiles(s)
	v.warnContexts(s)
	v.warnProjects(s)
	limits := s.Manager.Limits
	if used := len(s.Manager.Contexts); used >= limits.MaxContexts && limits.MaxContexts > 0 {
		v.warn(Warning{ID: "contexts", Severity: severityWarning, Title: "No more checkouts can be opened",
			Detail: fmt.Sprintf("%d of %d checkouts are open. The next one has to wait until an idle one can be released.", used, limits.MaxContexts),
			Action: "Close clients that you no longer need, or restart the service with a larger --max-contexts."})
	}
	if s.Manager.Queued > 0 && s.Manager.Active >= limits.MaxConcurrent {
		v.warn(Warning{ID: "queue", Severity: severityWarning, Title: "Requests are waiting for a free slot",
			Detail: fmt.Sprintf("%d requests are running, which is the limit, and %d more are queued.", s.Manager.Active, s.Manager.Queued),
			Action: "This passes on its own after a burst. If it stays, look for a long load on the timeline or raise --max-concurrent."})
	}
	// The quota belongs to the user, so one warning covers every checkout.
	slow := 0
	for _, c := range s.Manager.Contexts {
		if c.FullScans == watch.FullScansWatchLimit {
			slow++
		}
	}
	if slow > 0 {
		v.warn(Warning{ID: "watches", Severity: severityWarning, Title: "Linux allows no more file watches",
			Detail: fmt.Sprintf("Open checkouts without watches: %d. goplsd compares all their files for each request, so answers are slower.", slow),
			Action: "Raise fs.inotify.max_user_watches and fs.fanotify.max_user_marks with sysctl, or close other programs of this user that watch many files."})
	}
	if s.Access != nil {
		if reason, action, ok := s.Access.BlockedAccess(); ok {
			v.warn(Warning{ID: "access", Severity: severityCritical, Title: "goplsd cannot read a Go cache", Detail: reason + ".", Action: sentence(action)})
		}
	}
	if s.Index.ArtifactStoreUnavailable != "" {
		v.warn(Warning{ID: "store", Severity: severityWarning, Title: "Saved index data is unavailable",
			Detail: "The service works from memory only, so the index is rebuilt after a restart.",
			Action: "Run goplsd status to see the reason, and check that the user cache directory is private and writable."})
	}
}

func share(used, limit uint64) float64 {
	if limit == 0 {
		return 0
	}
	return float64(used) / float64(limit)
}

func pressure(ratio float64) string {
	if ratio >= .95 {
		return severityCritical
	}
	return severityWarning
}

// warnSystemFiles separates what goplsd holds in the shared file table from
// what everything else on the computer holds.
func (v *View) warnSystemFiles(s *status) {
	if s.System.OpenFiles == nil || s.System.MaxFiles == nil {
		return
	}
	used, limit := *s.System.OpenFiles, *s.System.MaxFiles
	ratio := share(used, limit)
	if ratio < .8 {
		return
	}
	var own uint64
	for _, p := range v.Processes {
		if p.OpenFiles != nil {
			own += *p.OpenFiles
		}
	}
	detail := fmt.Sprintf("%s of %s file table entries are in use. goplsd and its helpers hold %s of them (%s).",
		number(used), number(limit), number(own), percent(share(own, used)))
	action := "Close clients of the worktrees you no longer need. They release their files after the idle period."
	if share(own, used) < .5 {
		action = "Most of the open files belong to other programs. Find them with lsof before you close goplsd clients."
	}
	v.warn(Warning{ID: "system-files", Severity: pressure(ratio), Title: "This computer is running out of open files",
		Detail: detail, Action: action, Budget: &Budget{Name: "Open files on this computer", Scope: "system", Used: used, Limit: limit, Unit: "count"}})
}

func (v *View) warnDaemonFiles(s *status) {
	daemon := s.Processes.Daemon
	if daemon.OpenFiles == nil || daemon.OpenFilesLimit == nil {
		return
	}
	used, limit := *daemon.OpenFiles, *daemon.OpenFilesLimit
	ratio := share(used, limit)
	if ratio < .8 {
		return
	}
	v.warn(Warning{ID: "daemon-files", Severity: pressure(ratio), Title: "The goplsd service is close to its own file limit",
		Detail: fmt.Sprintf("The service has %s files open and may open %s. Other programs do not count against this limit.", number(used), number(limit)),
		Action: "Close idle clients, or start the service from a shell or login service with a higher open file limit (ulimit -n).",
		Budget: &Budget{Name: "Open files in the service", Scope: "process", Used: used, Limit: limit, Unit: "count"}})
}

const filterAdvice = `Exclude generated and vendored frontend directories with directoryFilters in the project profile, for example ["-**/node_modules", "-**/dist"]. If all files are needed, raise `

func (v *View) warnContexts(s *status) {
	limits := s.Manager.Limits
	for _, c := range v.Contexts {
		place := c.place()
		if c.InventoryFiles != nil {
			for _, budget := range []struct {
				name, flag string
				used       uint64
				limit      uint64
				unit       string
			}{
				{"Files scanned", "--max-files", uint64(max(*c.InventoryFiles, 0)), uint64(max(limits.MaxFiles, 0)), "count"},
				{"Bytes scanned", "--max-inventory-bytes", uint64(max(*c.InventoryBytes, 0)), uint64(max(limits.MaxInventoryBytes, 0)), "bytes"},
			} {
				ratio := share(budget.used, budget.limit)
				if ratio < .8 {
					continue
				}
				used, limit := number(budget.used)+" files", number(budget.limit)
				if budget.unit == "bytes" {
					used, limit = mebibytes(budget.used), mebibytes(budget.limit)
				}
				v.warn(Warning{ID: "inventory-" + budget.flag + "-" + c.ID, Severity: pressure(ratio), Title: place + " is close to its inventory limit",
					Detail:    fmt.Sprintf("The checkout inventory holds %s. The service refuses the workspace above %s.", used, limit),
					Action:    filterAdvice + "goplsd serve " + budget.flag + ".",
					ProjectID: c.ProjectID, ContextID: c.ID,
					Budget: &Budget{Name: budget.name, Scope: place, ContextID: c.ID, Used: budget.used, Limit: budget.limit, Unit: budget.unit}})
			}
		}
		if c.Phase == stateAnalyzing && !c.CreatedAt.IsZero() {
			since := c.CreatedAt
			if c.AnalyzedAt.After(since) {
				since = c.AnalyzedAt
			}
			if wait := v.SampledAt.Sub(since); c.AnalyzedAt.IsZero() && wait >= slowLoad {
				v.warn(Warning{ID: "slow-" + c.ID, Severity: severityWarning, Title: place + " is still loading",
					Detail:    fmt.Sprintf("Its first load has been running for %d seconds. The limit is %d seconds.", int(wait.Seconds()), int(limits.InitializationTimeout.Seconds())),
					Action:    "Check for an access prompt from the operating system, a slow disk, or a Go command that waits. goplsd doctor --root checks the workspace.",
					ProjectID: c.ProjectID, ContextID: c.ID})
			}
		}
	}
}

func (v *View) warnProjects(s *status) {
	limits := s.Manager.Limits
	for _, p := range v.Projects {
		if p.State == stateUnavailable {
			v.warn(Warning{ID: "unavailable-" + p.ID, Severity: severityWarning, Title: "The folder of " + p.Name + " cannot be read",
				Detail:    "It was moved or deleted, its disk is not connected, or this user may not open it.",
				Action:    "Make the folder available again, or remove the project with goplsd project remove.",
				ProjectID: p.ID})
			continue
		}
		if p.State != stateFailed || p.Failure == nil {
			continue
		}
		w := Warning{ID: "failed-" + p.ID, Severity: severityCritical, Title: p.Name + " could not be analyzed",
			Detail: sentence(p.Failure.Message), Action: p.Failure.Remediation, ProjectID: p.ID}
		if p.Failure.Code == string(contract.CodeResourceExhausted) && strings.Contains(p.Failure.Message, "inventory") {
			// The scan stops at the limit, so the real size is unknown.
			w.Title = p.Name + " has too many files to analyze"
			w.Detail = fmt.Sprintf("The scan stopped after more than %s files or %s, which are the limits for one workspace. A saved-file index also counts the packages it depends on.",
				number(uint64(max(limits.MaxFiles, 0))), mebibytes(uint64(max(limits.MaxInventoryBytes, 0))))
			if largest := (contract.Failure{Message: p.Failure.Message}).LargestDirectories(); largest != "" {
				w.Detail += " The largest directories are " + largest + "."
			}
			w.Action = filterAdvice + "goplsd serve --max-files or --max-inventory-bytes."
		}
		v.warn(w)
	}
}

func sentence(text string) string {
	if text == "" {
		return "The service gave no reason."
	}
	return strings.ToUpper(text[:1]) + strings.TrimSuffix(text[1:], ".") + "."
}

func number(value uint64) string {
	digits := strconv.FormatUint(value, 10)
	for i := len(digits) - 3; i > 0; i -= 3 {
		digits = digits[:i] + "," + digits[i:]
	}
	return digits
}

func mebibytes(value uint64) string { return number(value>>20) + " MiB" }

func percent(ratio float64) string {
	if ratio > 0 && ratio < .01 {
		return "less than 1%"
	}
	return strconv.Itoa(int(ratio*100+.5)) + "%"
}

// compareSeverity puts critical warnings first.
func compareSeverity(a, b Warning) int {
	rank := func(w Warning) int {
		if w.Severity == severityCritical {
			return 0
		}
		return 1
	}
	return cmp.Compare(rank(a), rank(b))
}
