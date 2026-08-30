package storage

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"localirs/internal/host"
)

const hostColumns = `id, name, kind, enabled, first_seen_at, last_seen_at`

// Reconcile inserts hosts the inventory has gained, advances last_seen_at on
// the ones it still lists, and DISABLES the ones it no longer does.
//
// Disabling rather than deleting is deliberate: a host's findings and sweep
// history reference its row, and deleting it would cascade that history away
// the moment someone edits a line in the inventory. A disabled host keeps its
// past while dropping out of future sweeps, which is what "removed from the
// fleet" actually means.
//
// The id on an incoming host is used only for a genuinely new row; an existing
// host keeps the id it already has, so nothing downstream that stored a host
// id ever finds it dangling.
func (p *Postgres) Reconcile(ctx context.Context, hosts []host.Host, at time.Time) (host.ReconcileResult, error) {
	// Defense in depth, deliberately duplicating host.Service's own refusal.
	// The disable step below is `name <> ALL($1)`, and an empty array makes
	// that vacuously true for every row -- so a caller reaching this method
	// directly, bypassing the service, would disable the entire fleet in one
	// statement. The service guard is the one that should fire; this one
	// exists because the consequence of the guard being missed is the whole
	// audit going silent, and that is too expensive to protect at exactly one
	// point in the call chain.
	if len(hosts) == 0 {
		return host.ReconcileResult{}, errors.New("refusing to reconcile an empty host set: that would disable every host at once")
	}

	var result host.ReconcileResult

	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return result, err
	}
	defer tx.Rollback(ctx)

	names := make([]string, 0, len(hosts))
	for _, item := range hosts {
		names = append(names, item.Name)

		var inserted bool
		if err := tx.QueryRow(ctx, `
			INSERT INTO hosts (id, name, kind, enabled, first_seen_at, last_seen_at)
			VALUES ($1, $2, $3, TRUE, $4, $4)
			ON CONFLICT (name) DO UPDATE
			SET kind = EXCLUDED.kind, enabled = TRUE, last_seen_at = EXCLUDED.last_seen_at
			RETURNING (xmax = 0)
		`, item.ID, item.Name, item.Kind, at).Scan(&inserted); err != nil {
			return result, err
		}
		if inserted {
			result.Added = append(result.Added, item.Name)
		} else {
			result.Seen = append(result.Seen, item.Name)
		}
	}

	rows, err := tx.Query(ctx, `
		UPDATE hosts SET enabled = FALSE
		WHERE enabled AND name <> ALL($1)
		RETURNING name
	`, names)
	if err != nil {
		return result, err
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return result, err
		}
		result.Removed = append(result.Removed, name)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return result, err
	}

	return result, tx.Commit(ctx)
}

func (p *Postgres) List(ctx context.Context) ([]host.Host, error) {
	rows, err := p.pool.Query(ctx, `SELECT `+hostColumns+` FROM hosts ORDER BY name ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := make([]host.Host, 0)
	for rows.Next() {
		var item host.Host
		if err := rows.Scan(&item.ID, &item.Name, &item.Kind, &item.Enabled, &item.FirstSeenAt, &item.LastSeenAt); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (p *Postgres) ByName(ctx context.Context, name string) (host.Host, error) {
	var item host.Host
	err := p.pool.QueryRow(ctx, `SELECT `+hostColumns+` FROM hosts WHERE name = $1`, name).
		Scan(&item.ID, &item.Name, &item.Kind, &item.Enabled, &item.FirstSeenAt, &item.LastSeenAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return host.Host{}, host.ErrNotFound
	}
	if err != nil {
		return host.Host{}, err
	}
	return item, nil
}

var _ host.Repository = (*Postgres)(nil)
