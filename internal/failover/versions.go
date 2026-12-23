package failover

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog/log"

	"github.com/lknappich/syncctl/internal/config"
	"github.com/lknappich/syncctl/internal/versionparity"
)

// verifyVersionParity blocks promotion on a proven GitLab major.minor or
// PostgreSQL major mismatch. As with db_key_base, a version that cannot be
// read only warns: the primary is usually dead by now.
func (c *Controller) verifyVersionParity(secondary *config.SiteConfig) func(context.Context) error {
	return func(ctx context.Context) error {
		for _, compare := range []func(context.Context, *config.SiteConfig) versionparity.Result{
			c.compareGitLab, c.comparePostgres,
		} {
			checkCtx, cancel := context.WithTimeout(ctx, c.parityTimeout)
			res := compare(checkCtx, secondary)
			cancel()
			switch {
			case res.Mismatch:
				return errors.New(res.Message)
			case res.Status != versionparity.StatusOK:
				log.Warn().Str("check", res.Check).Str("result", res.Message).
					Msg("version parity not confirmed; continuing")
			}
		}
		return nil
	}
}

func (c *Controller) compareGitLab(ctx context.Context, secondary *config.SiteConfig) versionparity.Result {
	return versionparity.CompareGitLab(ctx, c.cfg.Primary.SSHHost, secondary.SSHHost, c.remote)
}

func (c *Controller) comparePostgres(ctx context.Context, secondary *config.SiteConfig) versionparity.Result {
	unread := func(site string, err error) versionparity.Result {
		return versionparity.Result{Check: versionparity.CheckPostgres, Status: versionparity.StatusWarn,
			Message: site + " database: " + err.Error()}
	}
	primaryDB, closePrimary, err := c.openDB(ctx, c.cfg.Primary.Postgres)
	if err != nil {
		return unread("primary", err)
	}
	defer closePrimary()
	secondaryDB, closeSecondary, err := c.openDB(ctx, secondary.Postgres)
	if err != nil {
		return unread("secondary", err)
	}
	defer closeSecondary()
	return versionparity.ComparePostgres(ctx, primaryDB, secondaryDB)
}

type poolQuerier struct{ pool *pgxpool.Pool }

func (q poolQuerier) QueryRow(ctx context.Context, sql string, args ...any) versionparity.Row {
	return q.pool.QueryRow(ctx, sql, args...)
}

func openPool(ctx context.Context, pg config.PostgresConfig) (versionparity.Querier, func(), error) {
	pool, err := pgxpool.New(ctx, pg.DSN())
	if err != nil {
		return nil, nil, err
	}
	return poolQuerier{pool}, pool.Close, nil
}
