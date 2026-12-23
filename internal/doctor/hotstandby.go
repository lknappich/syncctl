package doctor

import (
	"errors"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/lknappich/syncctl/internal/pgstate"
)

// hotStandbyOffCheck recognizes a standby that rejects every connection
// because hot_standby is off: failover cannot read its state either.
func hotStandbyOffCheck(label string, err error) (Check, bool) {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || !pgstate.IsHotStandbyOff(pgErr.Detail) {
		return Check{}, false
	}
	return Check{Name: "pg:" + label + ":in_recovery", Category: "postgres",
		Status: "FAIL", Detail: pgstate.ErrHotStandbyOff.Error()}, true
}
