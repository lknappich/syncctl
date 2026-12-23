package doctor

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/lknappich/syncctl/internal/config"
)

func TestPGInRecoveryCheckReportsHotStandbyOff(t *testing.T) {
	rejected := &pgconn.PgError{Code: "57P03", Message: "the database system is not accepting connections",
		Detail: "Hot standby mode is disabled."}
	pool := &mockPool{queryRowFn: func(context.Context, string, ...any) Row {
		return &mockRow{scanFn: func(...any) error { return fmt.Errorf("connect: %w", rejected) }}
	}}
	for name, pf := range map[string]PoolFactory{
		"query":   fakePoolFactory(pool),
		"connect": errPoolFactory(rejected),
	} {
		c := pgInRecoveryCheck(context.Background(), "secondary:s", config.PostgresConfig{Host: "h"}, pf)
		if c.Status != "FAIL" || !strings.Contains(c.Detail, "postgresql['hot_standby'] = \"on\"") {
			t.Errorf("%s: %s %q, want FAIL naming the hot_standby setting", name, c.Status, c.Detail)
		}
	}
}
