package migrate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

var ErrOutOfOrder = errors.New("migrate: step IDs must be strictly increasing")

// See docs/storage.md, "Migrations".
type Step struct {
	ID         int
	Name       string
	Statements []string
	SQLiteRun  func(ctx context.Context, tx *sql.Tx) error
}

func validateSteps(steps []Step) error {
	if len(steps) == 0 {
		return nil
	}
	prev := 0
	for _, s := range steps {
		if s.ID <= 0 {
			return fmt.Errorf("migrate: step %q has invalid ID %d", s.Name, s.ID)
		}
		if s.ID <= prev {
			return ErrOutOfOrder
		}
		prev = s.ID
	}
	return nil
}
