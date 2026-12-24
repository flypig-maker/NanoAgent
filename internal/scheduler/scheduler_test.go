package scheduler

import (
	"path/filepath"
	"testing"
	"time"

	"nanoagent/internal/policy"
)

func TestNextRun(t *testing.T) {
	base := time.Date(2026, 10, 28, 10, 0, 0, 0, time.Local)
	if got, err := NextRun("every 30m", base); err != nil || !got.Equal(base.Add(30*time.Minute)) {
		t.Fatalf("every 30m: got %v, err %v", got, err)
	}
	if got, err := NextRun("every 2h", base); err != nil || !got.Equal(base.Add(2*time.Hour)) {
		t.Fatalf("every 2h: got %v, err %v", got, err)
	}
	wantTomorrow := time.Date(2026, 10, 29, 9, 0, 0, 0, time.Local)
	if got, err := NextRun("daily 09:00", base); err != nil || !got.Equal(wantTomorrow) {
		t.Fatalf("daily 09:00: got %v, want %v, err %v", got, wantTomorrow, err)
	}
	wantToday := time.Date(2026, 10, 28, 11, 30, 0, 0, time.Local)
	if got, err := NextRun("daily 11:30", base); err != nil || !got.Equal(wantToday) {
		t.Fatalf("daily 11:30: got %v, want %v, err %v", got, wantToday, err)
	}
	for _, bad := range []string{"every 1m", "daily 25:00", "每天九点"} {
		if _, err := NextRun(bad, base); err == nil {
			t.Fatalf("expected error for invalid spec %q", bad)
		}
	}
}

func TestNoCatchUpAndPreauth(t *testing.T) {
	now := time.Date(2026, 10, 28, 8, 0, 0, 0, time.Local)
	path := filepath.Join(t.TempDir(), "t.json")
	s := New(path, func() time.Time { return now })

	task, err := s.Add("every 1h", "看看", "1", []string{"fetch_url"}, "task")
	if err != nil {
		t.Fatalf("add task: %v", err)
	}
	if _, err := s.Add("every 1h", "x", "1", []string{"run_shell"}, "task"); err == nil {
		t.Fatalf("run_shell must not be preauthorizable")
	}

	now = time.Date(2026, 10, 28, 13, 5, 0, 0, time.Local)
	due := s.Due()
	if len(due) != 1 {
		t.Fatalf("expected 1 due task, got %d", len(due))
	}
	s.MarkStarted(task)
	if len(s.Due()) != 0 {
		t.Fatalf("expected no due tasks immediately after mark started")
	}
	tasks := s.Tasks()
	if tasks[0].NextRun != "2026-10-28T14:05:00" {
		t.Fatalf("expected next_run 2026-10-28T14:05:00, got %s", tasks[0].NextRun)
	}
	reloaded := New(path, nil)
	if len(reloaded.Tasks()) != 1 || reloaded.Tasks()[0].ID != task.ID {
		t.Fatalf("expected persisted task reload to match")
	}
}

func TestTaskCannotScheduleTasksOrShellOrMemory(t *testing.T) {
	ws := t.TempDir()
	ask := MakeTaskAsk(Task{Allow: []string{"fetch_url", "write_file"}})
	pm := policy.NewManager(ws, nil, ask)
	if !pm.Check("fetch_url", map[string]any{"url": "https://x"}).Allowed {
		t.Fatalf("expected preauthorized fetch_url allowed")
	}
	if pm.Check("run_shell", map[string]any{"command": "ls"}).Allowed {
		t.Fatalf("expected run_shell denied in unattended task")
	}
	if pm.Check("schedule_task", map[string]any{"spec": "every 5m", "prompt": "x"}).Allowed {
		t.Fatalf("expected schedule_task denied in unattended task")
	}
	if pm.Check("remember", map[string]any{"action": "add", "text": "x"}).Allowed {
		t.Fatalf("expected remember denied in unattended task")
	}
	if !pm.Check("read_file", map[string]any{"path": "a.txt"}).Allowed {
		t.Fatalf("expected read_file allowed")
	}
}
