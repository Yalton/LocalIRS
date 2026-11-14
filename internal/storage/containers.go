package storage

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"localirs/internal/finding"
)

// replaceContainerInventories swaps each reported host's container list
// for the one this sweep saw, inside the sweep's transaction. Hosts the
// sweep could not inventory are not in the list and keep their rows.
func replaceContainerInventories(ctx context.Context, tx pgx.Tx, inventories []finding.ContainerInventory, runID uuid.UUID, at time.Time) error {
	for _, inventory := range inventories {
		if _, err := tx.Exec(ctx, `DELETE FROM container_inventory WHERE host_id = $1`, inventory.HostID); err != nil {
			return fmt.Errorf("clear container inventory %s: %w", inventory.HostID, err)
		}
		for _, c := range inventory.Containers {
			if _, err := tx.Exec(ctx, `
				INSERT INTO container_inventory
				    (host_id, name, state, image, image_id, compose_project, compose_working_dir, compose_service, run_id, updated_at)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
			`, inventory.HostID, c.Name, c.State, c.Image, c.ImageID, c.ComposeProject, c.ComposeWorkingDir, c.ComposeService, runID, at); err != nil {
				return fmt.Errorf("persist container %s/%s: %w", inventory.HostID, c.Name, err)
			}
		}
	}
	return nil
}

// ListContainers returns every host's latest container list, ordered by
// host name and then container name.
func (p *Postgres) ListContainers(ctx context.Context) ([]finding.Container, error) {
	rows, err := p.pool.Query(ctx, `
		SELECT c.host_id, h.name, c.name, c.state, c.image, c.image_id,
		       c.compose_project, c.compose_working_dir, c.compose_service, COALESCE(c.dataset_id, c.run_id), c.updated_at
		FROM container_inventory c
		JOIN hosts h ON h.id = c.host_id
		ORDER BY h.name, c.name
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]finding.Container, 0)
	for rows.Next() {
		var c finding.Container
		if err := rows.Scan(&c.HostID, &c.HostName, &c.Name, &c.State, &c.Image, &c.ImageID,
			&c.ComposeProject, &c.ComposeWorkingDir, &c.ComposeService, &c.DatasetID, &c.UpdatedAt); err != nil {
			return nil, err
		}
		items = append(items, c)
	}
	return items, rows.Err()
}
