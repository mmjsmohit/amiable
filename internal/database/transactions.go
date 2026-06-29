package database

import (
	"context"
	"fmt"

	sqlcgen "github.com/mmjsmohit/amiable/internal/database/sqlc"
)

func (s *Store) CreateProjectWithInitialMessage(
	ctx context.Context,
	projectParams sqlcgen.CreateProjectParams,
	msgParams sqlcgen.CreateConversationEntryParams,
) (sqlcgen.Project, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return sqlcgen.Project{}, fmt.Errorf("Failed to begin txn: %v", err)
	}

	defer tx.Rollback(ctx)

	qtx := s.Queries.WithTx(tx)

	project, err := qtx.CreateProject(ctx, projectParams)

	if err != nil {
		return sqlcgen.Project{}, fmt.Errorf("Failed to create project: %v", err)
	}

	msgParams.ProjectID = project.ID
	if _, err := qtx.CreateConversationEntry(ctx, msgParams); err != nil {
		return sqlcgen.Project{}, fmt.Errorf("Failed to create initial message: %v", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return sqlcgen.Project{}, fmt.Errorf("Failed to commit txn: %v", err)
	}

	return project, nil
}
