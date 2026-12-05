package postgres

import (
	"context"
	"fmt"
	"time"
)

// PutWorkflowDefinition stores the canonical definition def for a workflow
// version. Equal content leaves the row, and updated_at, as they were;
// different content for the same key replaces it (last writer wins).
func (s *Store) PutWorkflowDefinition(ctx context.Context, realm int64, name string, version int, def []byte, at time.Time) error {
	_, err := s.pool.Exec(ctx, `insert into workflow_definitions (realm_id, workflow_name, workflow_version, definition, updated_at)
		values ($1,$2,$3,$4::jsonb,$5)
		on conflict (realm_id, workflow_name, workflow_version) do update set
		definition = excluded.definition, updated_at = excluded.updated_at
		where workflow_definitions.definition is distinct from excluded.definition`,
		realm, name, int64(version), string(def), at)
	if err != nil {
		return fmt.Errorf("put workflow definition: %w", err)
	}
	return nil
}
