package failover

import (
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
