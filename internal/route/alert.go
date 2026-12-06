package route

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/marcosfons/dbmap/internal/config"
)

// A blocked route is the person's to fix, but an agent is usually the one reading dbmap's
// output. The alert puts it in front of the person while the call waits: Retry once fixed,
// Run fix to let dbmap run the fix, or Stop to send the agent the error with a message. The
// agent's call then succeeds or fails in the same tool call, instead of a new turn.

// Alert modes, from the env's or project's `alert` key or DBMAP_ALERT.
const (
	AlertDialog = "dialog"
	AlertNotify = "notify"
	AlertOff    = "off"
)

// AlertMode is how a blocked route on t reaches the person in this call. A person reading a
// terminal already sees the block, and a session without a desktop has nowhere to show it.
func AlertMode(t *config.Target, terminal bool) string {
	mode := t.Alert
	if v := os.Getenv("DBMAP_ALERT"); v != "" {
		mode = v
	}
	if terminal || !desktop() || (mode != AlertDialog && mode != AlertNotify) {
		return AlertOff
	}
	return mode
}

func desktop() bool {
	switch runtime.GOOS {
	case "darwin":
		return os.Getenv("SSH_CONNECTION") == ""
	case "linux":
		return os.Getenv("DISPLAY") != "" || os.Getenv("WAYLAND_DISPLAY") != ""
	}
	return false
}

// Notify shows a desktop notification and returns at once.
func Notify(b *Blocked) {
	title, msg := "dbmap: "+b.Target+" unreachable", b.What+". "+b.Fix
	switch runtime.GOOS {
	case "darwin":
		_ = exec.Command("osascript", "-e", "on run argv\ndisplay notification (item 2 of argv) with title (item 1 of argv)\nend run", title, msg).Start()
	case "linux":
		_ = exec.Command("notify-send", "-a", "dbmap", title, msg).Start()
	}
}

// Ask shows b in a dialog and waits for the person until deadline. It returns true when the
// route may work now (the person pressed Retry, or Run fix and the fix succeeded); otherwise b
// says what the person did. One dialog shows at a time across every dbmap process: a call that
// waited for another's dialog takes that answer when it was about the same target.
func Ask(ctx context.Context, b *Blocked, deadline time.Time) bool {
	asked := time.Now()
	lockPath := filepath.Join(config.StateDir(), "alert")
	var unlock func()
	for {
		u, err := config.TryLock(lockPath)
		if err != nil {
			return false
		}
		if u != nil {
			unlock = u
			break
		}
		if time.Now().After(deadline) {
			b.Person = "another dbmap call was already asking the person, who did not answer in time"
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(300 * time.Millisecond):
		}
	}
	defer unlock()
	if a, ok := lastAnswer(b.Target, asked); ok {
		if a.retry {
			return true
		}
		b.Person, b.Answered = a.text, true
		return false
	}
	failed := ""
	for {
		left := time.Until(deadline).Truncate(time.Second)
		if left < 5*time.Second {
			b.Person = "did not answer the alert in time"
			return false
		}
		choice, note, err := dialog(ctx, b, failed, left)
		switch {
		case errors.Is(err, errNoDialog):
			Notify(b)
			return false
		case err != nil:
			return false
		case choice == "":
			b.Person = "did not answer the alert (it closed after " + left.String() + ")"
			return false
		case choice == "Retry":
			saveAnswer(b.Target, true, "")
			return true
		case choice == "Run fix":
			if out, err := runFix(ctx, b.Run, deadline); err != nil {
				failed = "The fix failed: " + firstLine(out+" "+err.Error())
				continue
			}
			saveAnswer(b.Target, true, "")
			return true
		}
		b.Answered = true
		b.Person = "chose Stop on the alert"
		if note = strings.TrimSpace(note); note != "" {
			b.Person += " and wrote: " + strconv.Quote(note)
		}
		saveAnswer(b.Target, false, b.Person)
		return false
	}
}

var errNoDialog = errors.New("no dialog tool")

// dialog shows the block and returns the button pressed ("" when it closed by itself) and the
// message typed for the agent.
func dialog(ctx context.Context, b *Blocked, failed string, wait time.Duration) (string, string, error) {
	secs := strconv.Itoa(int(wait.Seconds()))
	var text strings.Builder
	fmt.Fprintf(&text, "%s cannot be reached: %s.\n\n", b.Target, b.What)
	if b.Why != "" {
		fmt.Fprintf(&text, "Why: %s\n", b.Why)
	}
	if b.Fix != "" {
		fmt.Fprintf(&text, "Fix: %s\n", b.Fix)
	}
	if failed != "" {
		fmt.Fprintf(&text, "\n%s\n", failed)
	}
	text.WriteString("\nAn agent is waiting for this answer. Fix it and press Retry")
	if b.Run != "" {
		fmt.Fprintf(&text, ", or Run fix to run `%s`", b.Run)
	}
	fmt.Fprintf(&text, ". Stop sends the agent the error with what you write below. Closes by itself in %ss.", secs)
	switch runtime.GOOS {
	case "darwin":
		return macDialog(ctx, text.String(), secs, b.Run != "")
	case "linux":
		return zenity(ctx, text.String(), secs, b.Run != "")
	}
	return "", "", errNoDialog
}

const macScript = `on run argv
	set secs to (item 2 of argv) as integer
	if item 3 of argv is "fix" then
		set btns to {"Stop", "Run fix", "Retry"}
	else
		set btns to {"Stop", "Retry"}
	end if
	activate
	with timeout of (secs + 30) seconds
		set r to display dialog (item 1 of argv) with title "dbmap" default answer "" buttons btns default button "Retry" giving up after secs with icon caution
	end timeout
	return (button returned of r) & linefeed & (text returned of r)
end run`

func macDialog(ctx context.Context, text, secs string, fix bool) (string, string, error) {
	arg := ""
	if fix {
		arg = "fix"
	}
	out, err := exec.CommandContext(ctx, "osascript", "-e", macScript, text, secs, arg).Output()
	if err != nil {
		if _, look := exec.LookPath("osascript"); look != nil {
			return "", "", errNoDialog
		}
		return "", "", err
	}
	button, note, _ := strings.Cut(strings.TrimRight(string(out), "\n"), "\n")
	return button, note, nil
}

// zenity has no text field in a question, so on Linux Stop carries no message.
func zenity(ctx context.Context, text, secs string, fix bool) (string, string, error) {
	if _, err := exec.LookPath("zenity"); err != nil {
		return "", "", errNoDialog
	}
	args := []string{"--question", "--title=dbmap", "--no-markup", "--text=" + text, "--ok-label=Retry", "--cancel-label=Stop", "--timeout=" + secs}
	if fix {
		args = append(args, "--extra-button=Run fix")
	}
	out, err := exec.CommandContext(ctx, "zenity", args...).Output()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return "Retry", "", nil
	case errors.As(err, &exit) && exit.ExitCode() == 5:
		return "", "", nil // timed out
	case errors.As(err, &exit) && strings.TrimSpace(string(out)) == "Run fix":
		return "Run fix", "", nil
	case errors.As(err, &exit) && exit.ExitCode() == 1:
		return "Stop", "", nil
	}
	return "", "", err
}

// runFix runs the fix the person asked for, bounded by what is left of the wait.
func runFix(ctx context.Context, cmd string, deadline time.Time) (string, error) {
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	out, err := exec.CommandContext(ctx, "sh", "-c", cmd).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// The last answer is kept a minute, so calls that waited behind a dialog take its answer
// instead of asking again.
type answer struct {
	retry bool
	text  string
}

func answerPath() string { return filepath.Join(config.StateDir(), "alert.last") }

func saveAnswer(target string, retry bool, text string) {
	line := fmt.Sprintf("%s\t%d\t%t\t%s", target, time.Now().UnixMilli(), retry, text)
	_ = config.WriteAtomic(answerPath(), []byte(line))
}

// lastAnswer is the answer given about target after since, if any.
func lastAnswer(target string, since time.Time) (answer, bool) {
	b, err := os.ReadFile(answerPath())
	if err != nil {
		return answer{}, false
	}
	f := strings.SplitN(string(b), "\t", 4)
	if len(f) != 4 || f[0] != target {
		return answer{}, false
	}
	ms, err := strconv.ParseInt(f[1], 10, 64)
	if err != nil || time.UnixMilli(ms).Before(since) {
		return answer{}, false
	}
	return answer{retry: f[2] == "true", text: f[3]}, true
}
