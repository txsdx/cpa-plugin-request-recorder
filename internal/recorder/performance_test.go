package recorder

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/txsdx/cpa-plugin-request-recorder/internal/wire"
	bolt "go.etcd.io/bbolt"
)

// Synthetic fixtures contain no real requests, credentials, or image URLs.
func benchmarkCatalog(b *testing.B, count int) *Store {
	b.Helper()
	s, err := Open(filepath.Join(b.TempDir(), "catalog.db"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { s.Close() })
	err = s.update(0, func(tx *bolt.Tx) error {
		for i := 0; i < count; i++ {
			r := Summary{ID: fmt.Sprintf("record-%06d", i), KeyID: fmt.Sprintf("%064x", i%10), Model: "benchmark-model", Outcome: "succeeded", StartedAt: time.Unix(1_700_000_000+int64(i), 0), LatestPrompt: strings.Repeat("synthetic user prompt ", 20), LatestResponse: strings.Repeat("synthetic model answer ", 40)}
			if i%10 == 0 {
				r.Outcome = "rejected"
			}
			raw, _ := json.Marshal(r)
			if err := tx.Bucket(summaries).Put([]byte(r.ID), raw); err != nil {
				return err
			}
			if err := tx.Bucket(ordering).Put(orderKey(r), []byte(r.ID)); err != nil {
				return err
			}
		}
		var counts [24]byte
		binary.BigEndian.PutUint64(counts[:8], uint64(count))
		binary.BigEndian.PutUint64(counts[8:16], uint64((count+9)/10))
		return tx.Bucket(storageMeta).Put([]byte("catalog_counts"), counts[:])
	})
	if err != nil {
		b.Fatal(err)
	}
	return s
}

// Bypass the response cache: this also measures refresh cost while new requests
// continuously change the catalog. Both totals and pagination must stay exact.
func BenchmarkCatalogUncached(b *testing.B) {
	s := benchmarkCatalog(b, 10000)
	for _, rejected := range []bool{false, true} {
		b.Run(fmt.Sprintf("ignore_rejected_%t", rejected), func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := s.List(Filter{IgnoreRejected: rejected}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkCatalogRefresh(b *testing.B) {
	s := benchmarkCatalog(b, 10000)
	e := &Engine{store: s, cfg: DefaultConfig()}
	for _, tc := range []struct{ name, query string }{{"all", ""}, {"ignore_rejected", "ignore_rejected=true"}, {"search", "q=synthetic"}} {
		b.Run(tc.name, func(b *testing.B) {
			query, _ := url.ParseQuery(tc.query)
			req := wire.ManagementRequest{Method: "GET", Path: APIBase + "/records", Query: query}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if response := e.Management(req, nil); response.StatusCode != 200 {
					b.Fatal(response.StatusCode)
				}
			}
		})
	}
}

func benchmarkLongRecord(b *testing.B) (*Store, string) {
	b.Helper()
	s, err := Open(filepath.Join(b.TempDir(), "long.db"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { s.Close() })
	var text strings.Builder
	for text.Len() < 1<<20 {
		fmt.Fprintf(&text, "Synthetic paragraph %08d: the user and model retain complete conversation text.\n", text.Len())
	}
	r := &Record{Summary: Summary{ID: "long-record", KeyID: fingerprint("synthetic-benchmark-key"), StartedAt: time.Now(), Outcome: "succeeded"}, RequestHeaders: map[string][]string{"X-Session-Id": {"benchmark-session"}}, RequestBody: chatRequest(chat("user", text.String())), ResponseBody: branchReply("resp_root", text.String())}
	if err := s.Save(r); err != nil {
		b.Fatal(err)
	}
	if err := s.SetImages(r.ID, []ImageAsset{}); err != nil {
		b.Fatal(err)
	}
	return s, r.ID
}

func BenchmarkConversationSave(b *testing.B) {
	s, id := benchmarkLongRecord(b)
	r, err := s.Get(id)
	if err != nil {
		b.Fatal(err)
	}
	// Regenerate at a recorded boundary, keeping history size stable even when
	// the benchmark calibrator changes b.N. User-only incremental input appends.
	r.RequestBody = `{"previous_response_id":"resp_root","input":"regenerated followup"}`
	response := decode(r.ResponseBody)
	response["id"] = "resp_followup"
	body, _ := json.Marshal(response)
	r.ResponseBody = string(body)
	r.RequestID = "initial-followup"
	r.StartedAt = r.StartedAt.Add(time.Millisecond)
	if err := s.Save(r); err != nil {
		b.Fatal(err)
	}
	historySize := len(r.ConversationHistory)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r.RequestID = fmt.Sprintf("regeneration-%d", i)
		r.StartedAt = r.StartedAt.Add(time.Millisecond)
		if err := s.Save(r); err != nil {
			b.Fatal(err)
		}
		if len(r.ConversationHistory) != historySize {
			b.Fatal("benchmark history must stay fixed in size")
		}
	}
}

func BenchmarkRecordRead(b *testing.B) {
	s, id := benchmarkLongRecord(b)
	e := &Engine{store: s, cfg: DefaultConfig(), images: &assetArchive{}}
	for _, view := range []string{"full", "chat"} {
		b.Run(view, func(b *testing.B) {
			query := url.Values{"id": {id}}
			if view == "chat" {
				query.Set("view", "chat")
			}
			req := wire.ManagementRequest{Method: "GET", Path: APIBase + "/record", Query: query}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if response := e.Management(req, nil); response.StatusCode != 200 {
					b.Fatal(response.StatusCode)
				}
			}
		})
	}
}

// Build distinct image/file payloads, so content deduplication cannot hide
// the cost of repeatedly reading a multimodal transcript.
func benchmarkMediaRequest(turn, count int) string {
	random := rand.NewChaCha8([32]byte{byte(turn), byte(turn >> 8)})
	payload := make([]byte, 3<<19)
	parts := make([]map[string]any, 0, count+1)
	parts = append(parts, map[string]any{"type": "input_text", "text": fmt.Sprintf("synthetic turn %d", turn)})
	for i := 0; i < count; i++ {
		random.Read(payload)
		// A valid signature is enough for the archive MIME detector.
		copy(payload, "\x89PNG\r\n\x1a\n")
		encoded := base64.StdEncoding.EncodeToString(payload)
		if i%2 == 0 {
			parts = append(parts, map[string]any{"type": "input_image", "image_url": "data:image/png;base64," + encoded})
		} else {
			parts = append(parts, map[string]any{"type": "input_file", "filename": fmt.Sprintf("synthetic-%d.bin", i), "file_data": "data:application/octet-stream;base64," + encoded})
		}
	}
	body, _ := json.Marshal(map[string]any{"input": []any{map[string]any{"role": "user", "content": parts}}})
	return string(body)
}

func BenchmarkMultimodalHistory(b *testing.B) {
	for _, name := range []string{"match", "store", "archive", "request_hook", "hooks", "hooks_parallel", "context"} {
		b.Run(name, func(b *testing.B) {
			s, err := Open(filepath.Join(b.TempDir(), "multimodal.db"))
			if err != nil {
				b.Fatal(err)
			}
			defer s.Close()
			cfg := DefaultConfig()
			cfg.DBPath = filepath.Join(b.TempDir(), "archive.db")
			e := &Engine{store: s, cfg: cfg, active: map[string]*active{}, finished: map[string]time.Time{}, skipped: map[string]time.Time{}, recentUsage: map[string]*usageExecution{}, recentUsageTraces: map[string]map[string]*usageExecution{}, usageOwners: map[string]string{}}
			e.images, err = newImageArchive(cfg, s)
			if err != nil {
				b.Fatal(err)
			}
			defer e.images.close()
			e.files, err = newFileArchive(cfg, s)
			if err != nil {
				b.Fatal(err)
			}
			defer e.files.close()
			session := "benchmark-media"
			if name == "context" {
				session = ""
			}
			keyID := fingerprint("media-benchmark")
			headers := http.Header{}
			if session != "" {
				headers.Set("X-Session-ID", session)
			}
			record := func(id, request, response string, turn int) *Record {
				now := time.Unix(1_700_000_000+int64(turn), 0)
				return &Record{
					Summary:        Summary{ID: id, KeyID: keyID, StartedAt: now, CompletedAt: now.Add(time.Second)},
					RequestHeaders: headers, RequestBody: request, ResponseBody: response,
				}
			}
			seed := record("media-seed", benchmarkMediaRequest(1, 24), branchReply("resp_media_seed", "synthetic assistant anchor"), 1)
			if err := s.Save(seed); err != nil {
				b.Fatal(err)
			}
			next := benchmarkMediaRequest(2, 12)
			if name == "context" {
				first := strings.TrimSuffix(strings.TrimPrefix(seed.RequestBody, `{"input":[`), `]}`)
				second := strings.TrimSuffix(strings.TrimPrefix(next, `{"input":[`), `]}`)
				next = `{"input":[` + first + `,{"role":"assistant","content":"synthetic assistant anchor"},` + second + `]}`
			}
			response := branchReply("resp_media_next", "latest synthetic response")
			nextBytes, responseBytes := []byte(next), []byte(response)
			turn := func(i int) *Record {
				return record(fmt.Sprintf("media-%d", i), next, response, i+2)
			}
			hook := func(i int) error {
				r := turn(i)
				err := e.Request(wire.Request{RequestID: r.ID, Headers: r.RequestHeaders, Body: nextBytes, CallerScope: ""}, false)
				if err == nil {
					err = e.Usage(wire.Usage{RequestID: r.ID, APIKey: "media-benchmark"})
				}
				if err == nil {
					err = e.Response(wire.Response{RequestID: r.ID, Body: responseBytes}, false)
				}
				if err == nil {
					err = e.Complete(wire.Completion{RequestID: r.ID, StartedAt: r.StartedAt, Outcome: "succeeded"})
				}
				return err
			}
			if name == "archive" {
				if !e.images.process(seed.ID) || !e.files.process(seed.ID) {
					b.Fatal("initial archive failed")
				}
			}
			b.ReportAllocs()
			b.ResetTimer()
			var rejected atomic.Int64
			switch name {
			case "hooks_parallel":
				var sequence atomic.Int64
				b.RunParallel(func(pb *testing.PB) {
					for pb.Next() {
						if err := hook(int(sequence.Add(1))); err != nil {
							b.Error(err)
						}
					}
				})
			default:
				for i := 0; i < b.N; i++ {
					var err error
					switch name {
					case "match":
						_, err = s.prepareConversation(turn(i))
					case "store", "context":
						err = s.Save(turn(i))
					case "archive":
						if !e.images.process(seed.ID) || !e.files.process(seed.ID) {
							b.Fatal("archive refresh failed")
						}
					case "request_hook":
						err = e.Request(wire.Request{RequestID: fmt.Sprintf("hook-%d", i), Headers: seed.RequestHeaders, Body: nextBytes}, false)
					case "hooks":
						err = hook(i)
					}
					if err != nil {
						if !strings.Contains(err.Error(), "max_body_bytes") {
							b.Fatal(err)
						}
						rejected.Add(1)
					}
				}
			}
			b.StopTimer()
			b.ReportMetric(float64(rejected.Load()), "save-rejections")
			current, err := s.getConversation(seed.ID)
			if err != nil {
				b.Fatal(err)
			}
			b.ReportMetric(float64(current.ConversationTurns), "turns-recorded")
		})
	}
}

func TestHistoryContinuesAfterRepeatedOverflow(t *testing.T) {
	for _, explicit := range []bool{true, false} {
		t.Run(fmt.Sprintf("session_%t", explicit), func(t *testing.T) {
			s := conversationStore(t)
			s.historyLimit = 2200
			session := ""
			if explicit {
				session = "bounded"
			}
			var cumulative []map[string]any
			var stable string
			for i := 1; i <= 8; i++ {
				prompt := fmt.Sprintf("prompt-%02d ", i) + strings.Repeat("p", 240)
				reply := fmt.Sprintf("reply-%02d ", i) + strings.Repeat("r", 240)
				cumulative = append(cumulative, chat("user", prompt))
				current := cumulative
				if explicit {
					current = cumulative[len(cumulative)-1:]
				}
				turn := conversationTurn(fmt.Sprintf("overflow-%d", i), "overflow-key", session, chatRequest(current...), branchReply(fmt.Sprintf("resp_overflow_%d", i), reply), i)
				check(t, s.Save(turn))
				if stable == "" {
					stable = turn.ID
				}
				if turn.ID != stable || turn.ConversationTurns != i || len(turn.ConversationHistory) > s.historyLimit {
					t.Fatalf("turn %d did not advance bounded head: %+v", i, turn.Summary)
				}
				if !strings.Contains(turn.ConversationHistory, reply) || !strings.Contains(turn.ConversationHistory, "prompt-01") {
					t.Fatalf("turn %d lost prefix or current reply: %s", i, turn.ConversationHistory)
				}
				if i >= 3 && (!turn.HistoryPartial || !strings.Contains(turn.ConversationHistory, "history_gap")) {
					t.Fatalf("turn %d missing retained-range disclosure: %s", i, turn.ConversationHistory)
				}
				cumulative = append(cumulative, chat("assistant", reply))
			}
			assertConversationCount(t, s, 1)
			got, err := s.Get(stable)
			check(t, err)
			if !strings.Contains(got.ResponseBody, "reply-08") {
				t.Fatal("latest raw response missing")
			}
		})
	}
}

func TestBoundedHistoryMarksLatestExcerptWithoutCountingItAsOmitted(t *testing.T) {
	s := conversationStore(t)
	s.historyLimit = 1024
	r := conversationTurn("excerpt", "bounded", "excerpt", chatRequest(chat("user", "retained prompt")), chatReply("latest "+strings.Repeat("回答", 512)), 1)
	check(t, s.Save(r))
	messages := conversationMessages(r)
	if !r.HistoryPartial || len(messages) != 2 || !messages[1].ContentExcerpt || messages[1].OmittedMessages != 0 {
		t.Fatalf("latest response excerpt should be separate from omitted messages: %+v", messages)
	}
	if !strings.HasPrefix(messages[1].Content, "latest ") || !strings.Contains(r.ResponseBody, strings.Repeat("回答", 512)) {
		t.Fatal("response excerpt or original missing")
	}
}
