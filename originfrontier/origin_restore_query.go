package originfrontier

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

func (s *OriginStore) hasPendingMessage(ctx context.Context, id uint64, message string) (bool, error) {
	var present int
	err := s.read.QueryRowContext(ctx, "SELECT 1 FROM requests WHERE id=? AND state=0 AND message_id=?", id, message).Scan(&present)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func (s *OriginStore) pendingMessageIDs(ctx context.Context, ids []uint64) (map[uint64]string, error) {
	if len(ids) < 1 || len(ids) > 128 {
		return nil, errors.New("bounded pending-message query required")
	}
	args := make([]interface{}, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(args)), ",")
	rows, err := s.read.QueryContext(ctx, "SELECT id,message_id FROM requests WHERE state=0 AND id IN ("+placeholders+")", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	valid := map[uint64]string{}
	for rows.Next() {
		var id uint64
		var messageID string
		if err := rows.Scan(&id, &messageID); err != nil {
			return nil, err
		}
		valid[id] = messageID
	}
	return valid, rows.Err()
}
