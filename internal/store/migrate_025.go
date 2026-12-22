package store

import (
	"context"
	"fmt"
)

// Migration 025: the ledger's revisions carry the tags of their composition.
//
// resource_revisions gains `tags Map(String, String)`. A new estate gets it from ddl/014; an older one gets it here, by ALTER TABLE ... ADD
// COLUMN IF NOT EXISTS (an empty map for every existing revision: nothing is lost, nothing is rewritten). It runs at every start, so a
// database restored from a backup made before this release gets the column again on the next start. The previous release names its columns
// explicitly in its INSERT and SELECT, so it keeps working on a table that has the column.
func (s *Store) addRevisionTags(ctx context.Context) error {
	ex, err := s.tableExists(ctx, "resource_revisions")
	if err != nil {
		return fmt.Errorf("025: %w", err)
	}
	if !ex {
		return nil // a new estate: the DDL pass creates it with the column
	}
	has, err := s.hasColumn(ctx, "resource_revisions", "tags")
	if err != nil {
		return fmt.Errorf("025: %w", err)
	}
	if has {
		return nil
	}
	if err := s.conn.Exec(ctx, fmt.Sprintf("ALTER TABLE %s.resource_revisions ADD COLUMN IF NOT EXISTS tags Map(String, String)", s.db)); err != nil {
		return fmt.Errorf("025: resource_revisions.tags: %w", err)
	}
	s.log.Info("migration 025: column added", "table", "resource_revisions", "column", "tags")
	return nil
}
