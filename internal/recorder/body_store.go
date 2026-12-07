package recorder

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	bolt "go.etcd.io/bbolt"
)

var bodyChunks = []byte("body_chunks_v1")
var bodyCounts = []byte("body_chunk_refs_v1")

const maxChunkSize = 64 << 10

type bodyManifest struct {
	Size   int      `json:"size"`
	Chunks []string `json:"chunks"`
}
type storedRecord struct {
	Record
	StorageVersion int                     `json:"_storage_version,omitempty"`
	Bodies         map[string]bodyManifest `json:"_bodies,omitempty"`
}

func recordBodyFields(r *Record) map[string]*string {
	return map[string]*string{"conversation_history": &r.ConversationHistory, "request_body": &r.RequestBody, "response_body": &r.ResponseBody}
}

// A content-defined boundary realigns after insertions. Shared conversation
// history and base64 payloads deduplicate even when JSON prefixes/offsets differ.
// Boundary hashes do not identify data; every stored chunk uses SHA-256.
var chunkGear = func() [256]uint64 {
	var table [256]uint64
	for i := range table {
		v := uint64(i) + 0x9e3779b97f4a7c15
		v = (v ^ (v >> 30)) * 0xbf58476d1ce4e5b9
		v = (v ^ (v >> 27)) * 0x94d049bb133111eb
		table[i] = v ^ (v >> 31)
	}
	return table
}()

func splitBody(body string, visit func(string)) {
	start := 0
	var rolling uint64
	for i := 0; i < len(body); i++ {
		rolling = rolling<<1 + chunkGear[body[i]]
		size := i + 1 - start
		if size >= maxChunkSize || size >= 4096 && rolling&0x3fff == 0 {
			visit(body[start : i+1])
			start, rolling = i+1, 0
		}
	}
	if start < len(body) {
		visit(body[start:])
	}
}

var bodyGzipWriters = sync.Pool{New: func() any {
	w, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
	return w
}}

type bodyGzipReader struct {
	buffer bytes.Reader
	reader gzip.Reader
}

var bodyGzipReaders = sync.Pool{New: func() any { return &bodyGzipReader{} }}

// Each chunk is at most 64 KiB. Use raw bytes when compression would expand it.
// Five-byte header: codec (0/raw, 1/gzip) and decoded length (big endian).
func encodeBodyChunk(body string) ([]byte, error) {
	var buf bytes.Buffer
	w := bodyGzipWriters.Get().(*gzip.Writer)
	w.Reset(&buf)
	_, err := io.WriteString(w, body)
	if err == nil {
		err = w.Close()
	}
	w.Reset(io.Discard)
	bodyGzipWriters.Put(w)
	if err != nil {
		return nil, err
	}
	codec, payload := byte(1), buf.Bytes()
	if len(payload) >= len(body) {
		codec, payload = 0, []byte(body)
	}
	out := make([]byte, 5+len(payload))
	out[0] = codec
	binary.BigEndian.PutUint32(out[1:5], uint32(len(body)))
	copy(out[5:], payload)
	return out, nil
}
func decodeBodyChunk(id string, data []byte, scratch []byte) ([]byte, error) {
	if len(data) < 5 {
		return nil, errors.New("truncated body chunk")
	}
	size := int(binary.BigEndian.Uint32(data[1:5]))
	if size < 1 || size > maxChunkSize {
		return nil, errors.New("invalid body chunk size")
	}
	body := data[5:]
	if data[0] == 1 {
		r := bodyGzipReaders.Get().(*bodyGzipReader)
		r.buffer.Reset(body)
		if err := r.reader.Reset(&r.buffer); err != nil {
			return nil, errors.New("invalid compressed body chunk")
		}
		// The extra byte detects expansion beyond the manifest and forces gzip
		// to validate its trailer/CRC, even for an exactly sized payload.
		decoded := scratch[:size+1]
		n := 0
		var err error
		for n < len(decoded) {
			var read int
			read, err = r.reader.Read(decoded[n:])
			n += read
			if err != nil {
				break
			}
		}
		_ = r.reader.Close()
		r.buffer.Reset(nil) // pooled readers must never retain a transaction's mmap
		bodyGzipReaders.Put(r)
		if err != nil && err != io.EOF {
			return nil, errors.New("body chunk decompression failed")
		}
		body = decoded[:n]
	} else if data[0] != 0 {
		return nil, errors.New("unsupported body chunk codec")
	}
	sum := sha256.Sum256(body)
	if len(body) != size || stringHex(sum) != id {
		return nil, errors.New("body chunk integrity check failed")
	}
	return body, nil
}

func stringHex(sum [32]byte) string {
	var encoded [64]byte
	hex.Encode(encoded[:], sum[:])
	return string(encoded[:])
}

func prepareStoredRecord(r *Record) (storedRecord, map[string]string) {
	stored := storedRecord{Record: *r, StorageVersion: 1, Bodies: map[string]bodyManifest{}}
	stored.Images, stored.Files, stored.KeyAlias = nil, nil, ""
	chunks := map[string]string{}
	add := func(name, value string) {
		manifest := bodyManifest{Size: len(value)}
		splitBody(value, func(body string) {
			id := stringHex(sha256.Sum256([]byte(body)))
			manifest.Chunks = append(manifest.Chunks, id)
			chunks[id] = body
		})
		stored.Bodies[name] = manifest
	}
	for name, field := range recordBodyFields(&stored.Record) {
		if *field != "" {
			add(name, *field)
			*field = ""
		}
	}
	for name, manifest := range r.inlineBodies {
		stored.Bodies[name] = manifest
		for _, id := range manifest.Chunks {
			if _, exists := chunks[id]; !exists {
				chunks[id] = "" // The transaction reuses an existing chunk.
			}
		}
	}
	for name, value := range r.inlineSources {
		add(name, value)
	}
	stored.inlineBodies, stored.inlineSources = nil, nil
	return stored, chunks
}
func storedChunkIDs(raw []byte) (map[string]bool, error) {
	var stored struct {
		StorageVersion int                     `json:"_storage_version"`
		Bodies         map[string]bodyManifest `json:"_bodies"`
	}
	if raw != nil {
		if err := json.Unmarshal(raw, &stored); err != nil {
			return nil, err
		}
	}
	if stored.StorageVersion != 1 && raw != nil {
		return nil, errors.New("unsupported record storage version")
	}
	ids := map[string]bool{}
	for _, body := range stored.Bodies {
		for _, id := range body.Chunks {
			ids[id] = true
		}
	}
	return ids, nil
}
func readStoredRecord(raw []byte) (storedRecord, error) {
	var stored storedRecord
	if err := json.Unmarshal(raw, &stored); err != nil {
		return stored, err
	}
	if stored.StorageVersion != 1 {
		return stored, errors.New("unsupported record storage version")
	}
	return stored, nil
}

func (stored *storedRecord) loadBodies(tx *bolt.Tx, historyOnly bool, limit int) (*Record, error) {
	_, hasHistory := stored.Bodies["conversation_history"]
	scratch := make([]byte, maxChunkSize+1)
	for name, field := range recordBodyFields(&stored.Record) {
		if historyOnly && hasHistory && name != "conversation_history" {
			continue
		}
		manifest, exists := stored.Bodies[name]
		if !exists {
			continue
		}
		if limit > 0 && manifest.Size > limit {
			return nil, errors.New("归档源超出后台读取上限")
		}
		body, err := readBody(tx, manifest, scratch)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		*field = body
	}
	return &stored.Record, nil
}

func readBody(tx *bolt.Tx, manifest bodyManifest, scratch []byte) (string, error) {
	if manifest.Size < 1 || len(manifest.Chunks) == 0 || manifest.Size < len(manifest.Chunks) || manifest.Size/maxChunkSize > len(manifest.Chunks) {
		return "", errors.New("invalid body manifest")
	}
	var body strings.Builder
	body.Grow(min(manifest.Size, 8<<20))
	for _, id := range manifest.Chunks {
		if !validSHA256(id) {
			return "", errors.New("invalid body reference")
		}
		chunk, err := decodeBodyChunk(id, tx.Bucket(bodyChunks).Get([]byte(id)), scratch)
		if err != nil {
			return "", err
		}
		if len(chunk) > manifest.Size-body.Len() {
			return "", errors.New("body manifest length mismatch")
		}
		body.Write(chunk)
	}
	if body.Len() != manifest.Size {
		return "", errors.New("body manifest length mismatch")
	}
	return body.String(), nil
}

// Only an inline asset belonging to this record can be resolved. Check its
// encoded size before allocating or decompressing it.
func (s *Store) readInline(id, ref string, maxBytes int64) (string, error) {
	var value string
	err := s.view(func(tx *bolt.Tx) error {
		raw := tx.Bucket(records).Get([]byte(id))
		if raw == nil {
			return ErrNotFound
		}
		stored, err := readStoredRecord(raw)
		if err != nil {
			return err
		}
		manifest, ok := stored.Bodies[ref]
		if !ok {
			return ErrNotFound
		}
		if int64(manifest.Size) > (maxBytes+2)/3*4+4096 {
			return errors.New("内嵌资源超过归档大小限制")
		}
		value, err = readBody(tx, manifest, make([]byte, maxChunkSize+1))
		return err
	})
	return value, err
}

func releaseBodyChunk(tx *bolt.Tx, id string) error {
	key := []byte(id)
	count := tx.Bucket(bodyCounts).Get(key)
	if len(count) != 8 || binary.BigEndian.Uint64(count) < 1 {
		return errors.New("invalid body reference count")
	}
	refs := binary.BigEndian.Uint64(count) - 1
	if refs == 0 {
		if err := tx.Bucket(bodyChunks).Delete(key); err != nil {
			return err
		}
		return tx.Bucket(bodyCounts).Delete(key)
	}
	var encoded [8]byte
	binary.BigEndian.PutUint64(encoded[:], refs)
	return tx.Bucket(bodyCounts).Put(key, encoded[:])
}
