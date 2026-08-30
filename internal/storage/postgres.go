package storage

import "github.com/jackc/pgx/v5/pgxpool"

// Postgres is the persistence surface for every LocalIRS aggregate. Methods
// for each live in their own file beside this one.
type Postgres struct {
	pool *pgxpool.Pool
}

func NewPostgres(pool *pgxpool.Pool) *Postgres { return &Postgres{pool: pool} }
