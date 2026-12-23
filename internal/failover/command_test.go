package failover

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestResumeCommandNamesTheConfig(t *testing.T) {
	f := newStandby()
	f.failOn = cmdStart + " sidekiq"
	fc := drillController(f)
	fc.SetConfigPath("/etc/syncctl/my site.yaml")
	err := fc.Promote(context.Background(), "s")
	want := "syncctl failover -c '/etc/syncctl/my site.yaml' --secondary s --yes --resume"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("err = %v, want %q", err, want)
	}
}

// One instruction: the outer error already says how to continue.
func TestPromoteTimeoutGivesOneInstruction(t *testing.T) {
	f := newStandby()
	f.recoverySQL = -1
	err := drillController(f).Promote(context.Background(), "s")
	if err == nil {
		t.Fatal("expected a timeout")
	}
	if n := strings.Count(err.Error(), "syncctl failover"); n != 1 || !strings.Contains(err.Error(), "--resume") {
		t.Errorf("err names %d commands:\n%v", n, err)
	}
}

// serve still syncs from the old primary; left running it copies old data
// over the new one, so stopping it comes before everything else.
func TestPostFailoverRunbookStartsByStoppingServe(t *testing.T) {
	fc := drillController(newStandby())
	var out bytes.Buffer
	fc.out = &out
	if err := fc.Promote(context.Background(), "s"); err != nil {
		t.Fatal(err)
	}
	_, items, _ := strings.Cut(out.String(), "=== POST-FAILOVER RUNBOOK ===\n")
	first, rest, _ := strings.Cut(items, "\n2. ")
	for _, want := range []string{"1. ", "syncctl serve", "old data over the new primary", "config"} {
		if !strings.Contains(first, want) {
			t.Errorf("first item lacks %q:\n%s", want, first)
		}
	}
	if !strings.HasPrefix(rest, "Update DNS") {
		t.Errorf("second item = %q", rest)
	}
}
