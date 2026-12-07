package recorder

import (
	"encoding/json"
	"errors"

	"github.com/txsdx/cpa-plugin-request-recorder/internal/wire"
	bolt "go.etcd.io/bbolt"
)

func (s *Store) recordMetadata(id string) (*Record, error) {
	var record storedRecord
	err := s.view(func(tx *bolt.Tx) error {
		key := []byte(id)
		raw := tx.Bucket(records).Get(key)
		if raw == nil {
			key = tx.Bucket(requestRecords).Get(key)
			if key != nil {
				raw = tx.Bucket(records).Get(key)
			}
		}
		if raw == nil {
			return ErrNotFound
		}
		var err error
		record, err = readStoredRecord(raw)
		return err
	})
	return &record.Record, err
}

func (s *Store) updateCurrentUsage(before *Record, usage wire.Usage) (*Record, error) {
	var after Record
	err := s.update(4096+len(before.UsageAttempts)*512+len(usage.Failure.Body), func(tx *bolt.Tx) error {
		id := []byte(before.ID)
		raw := tx.Bucket(records).Get(id)
		if raw == nil {
			return ErrNotFound
		}
		record, err := readStoredRecord(raw)
		if err != nil {
			return err
		}
		if record.RequestID != before.RequestID {
			return ErrNotFound
		}
		prior := record.Record
		// applyUsage edits both slices in place.
		record.UsageAttempts = append([]UsageAttempt(nil), prior.UsageAttempts...)
		record.Warnings = append([]string(nil), prior.Warnings...)
		applyUsage(&record.Record, usage)
		updateConversationTotals(&record.Record, &prior)
		if prior.TraceID != record.TraceID && record.TraceID != "" {
			if err := tx.Bucket(traces).Put([]byte(record.TraceID+"\x00"+record.ID), id); err != nil {
				return err
			}
		}
		if !prior.StartedAt.Equal(record.StartedAt) {
			if err := tx.Bucket(ordering).Delete(orderKey(prior.Summary)); err != nil {
				return err
			}
			if err := tx.Bucket(ordering).Put(orderKey(record.Summary), id); err != nil {
				return err
			}
		}
		next, err := json.Marshal(&record)
		if err != nil {
			return err
		}
		summary, err := json.Marshal(record.Summary)
		if err != nil {
			return err
		}
		if err := tx.Bucket(records).Put(id, next); err != nil {
			return err
		}
		if err := tx.Bucket(summaries).Put(id, summary); err != nil {
			return err
		}
		after = record.Record
		return updateCatalogCounts(tx, &prior.Summary, &record.Summary)
	})
	return &after, err
}

var errUsageStillCurrent = errors.New("usage belongs to the current execution")

// Update only cumulative accounting for a retired execution. The latest request,
// response, usage attempts, key identity and body manifests remain untouched.
// current asks the caller to use normal per-request usage handling instead.
func (s *Store) addDelayedUsage(conversationID, executionID string, delta int64, first bool) (current bool, err error) {
	err = s.update(4096, func(tx *bolt.Tx) error {
		id := []byte(conversationID)
		raw := tx.Bucket(records).Get(id)
		if raw == nil {
			return ErrNotFound
		}
		var record storedRecord
		if err := json.Unmarshal(raw, &record); err != nil {
			return err
		}
		if record.RequestID == executionID {
			return errUsageStillCurrent
		}
		totals := conversationTotals(&record.Record)
		totals.TotalTokens += delta
		if first {
			totals.TokenRequests++
		}
		record.ConversationTotals = &totals
		next, err := json.Marshal(&record)
		if err != nil {
			return err
		}
		summary, err := json.Marshal(record.Summary)
		if err != nil {
			return err
		}
		if err = tx.Bucket(records).Put(id, next); err != nil {
			return err
		}
		if err := tx.Bucket(summaries).Put(id, summary); err != nil {
			return err
		}
		return invalidateCatalog(tx)
	})
	if errors.Is(err, errUsageStillCurrent) {
		return true, nil
	}
	return false, err
}
