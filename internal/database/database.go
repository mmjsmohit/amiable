package database

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
	sqlcgen "github.com/mmjsmohit/amiable/internal/database/sqlc"
)

type Store struct {
	Queries *sqlcgen.Queries
	pool    *pgxpool.Pool
}

func Connect(ctx context.Context, databaseURL string) (*Store, error) {
	config, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, fmt.Errorf("Failed to parse database string: %v", err)
	}

	config.MaxConns = 10
	config.MinConns = 2

	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		return nil, fmt.Errorf("Failed to connect to the database using pooled connections: %v", err)
	}

	if err := pool.Ping(ctx); err != nil {
		return nil, fmt.Errorf("Failed to ping database, make sure it is accessible: %v", err)
	}

	return &Store{
		Queries: sqlcgen.New(pool),
		pool:    pool,
	}, nil
}

func (s *Store) Close() {
	s.pool.Close()
}

func (s *Store) Pool() *pgxpool.Pool {
	return s.pool
}
