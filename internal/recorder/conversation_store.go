package recorder

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash"
	"io"
	"strings"

	bolt "go.etcd.io/bbolt"
)

var conversationKeys = []byte("conversation_keys")
var conversationAliases = []byte("conversation_aliases")
var requestRecords = []byte("request_records")
var errObsoleteConversation = errors.New("obsolete conversation completion")

func conversationMessages(r *Record) []Message {
	var messages []Message
	if r.ConversationHistory != "" && json.NewDecoder(strings.NewReader(r.ConversationHistory)).Decode(&messages) == nil {
		for i := range messages {
			normalizeToolImages(&messages[i])
			normalizeMessageFiles(&messages[i])
		}
		return messages
	}
	return Conversation(r.RequestBody, r.ResponseBody)
}

func writeConversationField(h hash.Hash, value string) {
	var length [8]byte
	binary.BigEndian.PutUint64(length[:], uint64(len(value)))
	h.Write(length[:])
	writeHashString(h, value)
}

func writeHashString(h hash.Hash, value string) {
	const blockSize = 32 << 10
	if len(value) <= blockSize {
		_, _ = io.WriteString(h, value)
		return
	}
	block := make([]byte, blockSize)
	for len(value) > 0 {
		n := copy(block, value)
		_, _ = h.Write(block[:n])
		value = value[n:]
	}
}

func cachedContextID(m *Message) string {
	if m.ContextFingerprint != "" {
		return m.ContextFingerprint
	}
	if m.contextID == "" {
		m.contextID = contextMessageID(*m)
	}
	return m.contextID
}

func contextMessageID(m Message) string {
	h := sha256.New()
	content := m.Content
	name := m.Name
	if m.Kind == "tool_result" && m.ToolCallID != "" {
		name = "" // OpenAI clients may omit the optional result name.
	}
	if m.Kind == "tool_call" || m.Kind == "tool_result" {
		var value any
		if json.Unmarshal([]byte(content), &value) == nil {
			compact, _ := json.Marshal(value)
			content = string(compact)
		}
	}
	for _, value := range []string{m.Role, m.Kind, name, m.ToolCallID, content} {
		writeConversationField(h, value)
	}
	for _, image := range m.Images {
		writeConversationField(h, image.URL)
	}
	for _, f := range m.Files {
		for _, value := range []string{f.Filename, f.URL, f.Reference} {
			writeConversationField(h, value)
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

type contextPoint struct {
	digest string
	end    int
	role   string
}

func observableContext(m *Message) bool {
	return !m.ContentExcerpt && m.Kind != "reasoning" && m.Kind != "notice" && m.Choice == 0 &&
		m.Role != "system" && m.Role != "developer"
}

func contextPoints(messages []Message) []contextPoint {
	h := sha256.New()
	points := []contextPoint{}
	for i := range messages {
		m := &messages[i]
		// Clients commonly omit past reasoning; retain it in the archive while
		// matching only the observable conversation context they actually resend.
		if !observableContext(m) {
			continue
		}
		writeConversationField(h, cachedContextID(m))
		points = append(points, contextPoint{hex.EncodeToString(h.Sum(nil)), i + 1, m.Role})
	}
	return points
}
func contextKey(scope, kind, digest string) string { return scope + "\x00" + kind + ":" + digest }

func contextConfiguration(input []Message, body map[string]any) string {
	h := sha256.New()
	for i, message := range input {
		if message.Role == "system" || message.Role == "developer" {
			writeConversationField(h, cachedContextID(&input[i]))
		}
	}
	for _, field := range []string{"tools", "functions", "tool_choice", "response_format"} {
		if value := body[field]; value != nil {
			data, _ := json.Marshal(value)
			writeConversationField(h, field)
			writeConversationField(h, string(data))
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Called under the store writer lock so choosing and replacing a conversation
// head cannot race another turn. No fuzzy text or model/key-only grouping.
func (s *Store) prepareConversation(r *Record) ([]string, error) {
	if r.RequestID == "" {
		r.RequestID = r.ID
	}
	requestBody, responseBody := decode(r.RequestBody), decode(r.ResponseBody)
	body := unwrapRequest(requestBody)
	input := requestMessagesDecoded(r.RequestBody, body)
	output := responseMessagesDecoded(r.ResponseBody, responseBody)
	if r.ReasoningEffort == "" {
		r.ReasoningEffort = reasoningEffort(requestBody)
	}
	updateMessagePreviews(r, input, output)
	var finalMessages []Message
	var previous, parent *storedRecord
	var observed []contextPoint
	sources := map[string]string{}
	setHistory := func(messages []Message, latest int) error {
		resolveToolNames(messages)
		var err error
		r.ConversationHistory, finalMessages, err = boundedHistory(messages, latest, s.historyLimit)
		return err
	}
	responseID := str(responseBody["id"])
	for i := range output {
		output[i].ResponseID = responseID
		output[i].Source = "response"
	}
	for i := range input {
		input[i].Source = "request"
	}
	stampConversationTimes(input, output, r.StartedAt, r.CompletedAt)
	compactInline(input, sources, true)
	compactInline(output, sources, true)
	previousResponseID := str(body["previous_response_id"])
	linked := false
	turn := codexTurnMetadata(r)
	session := clientConversationIDDecoded(r, body, turn)
	r.ClientSessionID = session
	parentSession, fork := parentConversationIdentityDecoded(r, session, body, turn)
	r.IsFork = fork
	branchCandidate := parentSession != "" || fork
	scope := r.KeyID
	if r.CallerScope != "" {
		scope = "caller:" + r.CallerScope
	}
	var points []contextPoint
	var namespace string
	contextIndex := func() {
		if namespace == "" {
			namespace = scope + "/config:" + contextConfiguration(input, requestBody)
			points = contextPoints(input)
		}
	}
	keys := []string{}
	err := s.view(func(tx *bolt.Tx) error {
		decoded := map[string]*storedRecord{}
		load := func(id string) (*storedRecord, error) {
			if found, ok := decoded[id]; ok {
				return found, nil
			}
			raw := tx.Bucket(records).Get([]byte(id))
			if raw == nil {
				return nil, nil
			}
			found, err := readStoredRecord(raw)
			if err == nil {
				decoded[id] = &found
			}
			return &found, err
		}
		id := r.ID
		old, err := load(id)
		if err != nil {
			return err
		}
		if old != nil {
			if old.RequestID == r.RequestID || old.RequestID == "" && old.ID == r.RequestID {
				previous = old
			}
		}
		if scope == "" {
			return nil
		}
		read := func(key string) (*storedRecord, error) {
			value := tx.Bucket(conversationKeys).Get([]byte(key))
			if value == nil {
				return nil, nil
			}
			return load(string(value))
		}
		if session != "" {
			found, err := read(contextKey(scope, "session", session))
			if err != nil {
				return err
			}
			if found != nil && found.ClientSessionID == session {
				previous = found
			}
		}
		if previousResponseID != "" && (previous == nil || branchMayInherit(&previous.Record, r)) {
			found, err := read(contextKey(scope, "response", previousResponseID))
			if err != nil {
				return err
			}
			if found != nil && (previous == nil || found.ID != previous.ID) {
				foundSession := found.ClientSessionID
				distinct := session != "" && foundSession != "" && session != foundSession
				if distinct || branchCandidate && (found.Branch == nil || found.Branch.ParentSessionID != parentSession) {
					parent = found
					branchCandidate = true
					fork = true
				} else if previous == nil {
					previous, linked = found, true
				}
			}
		}
		if branchCandidate && (previous == nil || branchMayInherit(&previous.Record, r)) {
			if parentSession != "" {
				// An explicit parent wins over the global response index, which
				// can refer to an ancestor when the parent inherited that response.
				found, err := read(contextKey(scope, "session", parentSession))
				if err != nil {
					return err
				}
				parent = found
			}
			if parent != nil && (previous != nil && parent.ID == previous.ID || parent.ClientSessionID == session && session != "") {
				parent = nil
			}
		}
		if previous == nil && !branchCandidate {
			contextIndex()
			lookup := func(kind, digest string) (bool, error) {
				found, err := read(contextKey(namespace, kind, digest))
				if err != nil || found == nil {
					return false, err
				}
				if foundSession := found.ClientSessionID; session != "" && foundSession != "" && foundSession != session {
					return false, nil
				}
				previous = found
				return true, nil
			}
			if len(points) > 0 {
				if found, err := lookup("input", points[len(points)-1].digest); err != nil || found {
					return err
				}
			}
			for i := len(points) - 1; i >= 0; i-- {
				if found, err := lookup("head", points[i].digest); err != nil || found {
					return err
				}
				if found, err := lookup("state", points[i].digest); err != nil || found {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if previous != nil && previous.RequestID != r.RequestID && !r.StartedAt.IsZero() && previous.StartedAt.After(r.StartedAt) {
		r.Summary = previous.Summary
		return nil, errObsoleteConversation
	}
	loadHistory := func(stored *storedRecord) ([]Message, error) {
		if stored == nil {
			return nil, nil
		}
		err := s.view(func(tx *bolt.Tx) error {
			_, err := stored.loadBodies(tx, true, 0)
			return err
		})
		if err != nil {
			return nil, err
		}
		messages := conversationMessages(&stored.Record)
		compactInline(messages, sources, false)
		return messages, nil
	}

	if previous != nil {
		if previous.Branch != nil {
			branch := *previous.Branch
			r.Branch = &branch
		}
		r.InheritedResponseIDs = append([]string(nil), previous.InheritedResponseIDs...)
		r.IsFork = r.IsFork || previous.IsFork
		if session == "" {
			session = previous.ClientSessionID
			r.ClientSessionID = session
		}
		r.ID = previous.ID
		r.ConversationStartedAt = previous.ConversationStartedAt
		if r.ConversationStartedAt.IsZero() {
			r.ConversationStartedAt = previous.StartedAt
		}
		r.ConversationTurns = previous.ConversationTurns
		history, err := loadHistory(previous)
		if err != nil {
			return nil, err
		}
		if previous.RequestID == r.RequestID {
			if err := setHistory(history, len(history)); err != nil {
				return nil, err
			}
		} else {
			if previousResponseID != "" {
				end := responseHistoryEnd(history, previousResponseID)
				if end > 0 {
					history = history[:end]
					linked = true
					input = withoutHistoryNotice(input)
				} else {
					history = nil
				}
			}
			var messages []Message
			var latest int
			// An exact fingerprint of the previous observed head still
			// identifies its continuation when its transcript has a gap.
			headEnd := 0
			if previous.HistoryPartial && previousResponseID == "" && previous.ContextHead != "" {
				for _, point := range contextPoints(input) {
					if point.digest == previous.ContextHead {
						headEnd = point.end
						break
					}
				}
			}
			if headEnd > 0 {
				oldConfig, oldMessages := conversationConfiguration(history)
				config, _ := conversationConfiguration(input)
				if len(config) == 0 {
					config = oldConfig
				}
				messages = append(append([]Message{}, config...), oldMessages...)
				latest = len(messages)
				messages = append(append(messages, input[headEnd:]...), output...)
			} else {
				messages, latest = mergeConversation(history, input, output, session != "" || linked)
			}
			if err := setHistory(messages, latest); err != nil {
				return nil, err
			}
			r.ConversationTurns++
		}
	} else {
		if scope != "" {
			var random [16]byte
			if _, err := rand.Read(random[:]); err != nil {
				return nil, err
			}
			r.ID = "conv_" + hex.EncodeToString(random[:])
		}
		r.ConversationStartedAt = r.StartedAt
		r.ConversationTurns = 1
	}
	if branchCandidate && (previous == nil || branchMayInherit(&previous.Record, r)) {
		branch := &ConversationBranch{Kind: "child", ParentSessionID: parentSession, ResponseID: previousResponseID}
		if fork {
			branch.Kind, r.IsFork = "fork", true
		}
		if parent != nil {
			branch.ParentConversationID = parent.ID
			if branch.ParentSessionID == "" {
				branch.ParentSessionID = parent.ClientSessionID
			}
		}
		parentHistory, err := loadHistory(parent)
		if err != nil {
			return nil, err
		}
		inherited, status := inheritedBranchHistory(parentHistory, parent != nil, input, previousResponseID)
		branch.Status, r.Branch = status, branch
		if len(inherited) > 0 {
			messages, latest := mergeConversation(inherited, withoutHistoryNotice(input), output, status == "response")
			if err := setHistory(messages, latest); err != nil {
				return nil, err
			}
			r.InheritedResponseIDs = inheritedResponseIDs(inherited)
		}
	}
	if r.ConversationHistory == "" {
		messages := append(input, output...)
		if err := setHistory(messages, 0); err != nil {
			return nil, err
		}
	}
	var prior *Record
	if previous != nil {
		prior = &previous.Record
	}
	updateConversationTotals(r, prior)
	if finalMessages == nil {
		finalMessages = conversationMessages(r)
	}
	r.HistoryPartial = false
	for _, m := range finalMessages {
		r.HistoryPartial = r.HistoryPartial || m.OmittedMessages > 0 || m.ContentExcerpt
	}
	var warnings []string
	for _, warning := range r.Warnings {
		if warning != partialHistoryWarning {
			warnings = append(warnings, warning)
		}
	}
	r.Warnings = warnings
	if r.HistoryPartial {
		addWarning(r, partialHistoryWarning)
	}
	retainInline(r, finalMessages, sources, previous, parent)
	if (session == "" || r.HistoryPartial) && previousResponseID == "" && len(output) > 0 {
		observed = contextPoints(append(append([]Message{}, input...), output...))
	}
	r.ContextHead = ""
	if len(observed) > 0 && observed[len(observed)-1].role == "assistant" {
		r.ContextHead = observed[len(observed)-1].digest
	}
	steps := conversationSteps(finalMessages)
	r.ConversationSteps = &steps
	r.ImageCount, r.FileCount = 0, 0
	for _, m := range finalMessages {
		r.ImageCount += len(m.Images)
		r.FileCount += len(m.Files)
	}
	if scope != "" {
		inherited := map[string]bool{}
		for _, id := range r.InheritedResponseIDs {
			inherited[id] = true
		}
		for _, message := range finalMessages {
			if message.ResponseID != "" && !inherited[message.ResponseID] {
				keys = append(keys, contextKey(scope, "response", message.ResponseID))
			}
		}
		if session != "" {
			keys = append(keys, contextKey(scope, "session", session))
		} else {
			contextIndex()
			if r.HistoryPartial && r.ContextHead != "" {
				keys = append(keys, contextKey(namespace, "head", r.ContextHead))
			}
			if len(points) > 0 {
				keys = append(keys, contextKey(namespace, "input", points[len(points)-1].digest))
			}
			states := contextPoints(finalMessages)
			for i, point := range states {
				if i+1 == len(states) || states[i+1].role != point.role {
					kind := "input"
					if point.role == "assistant" {
						kind = "state"
					}
					keys = append(keys, contextKey(namespace, kind, point.digest))
				}
			}
		}
	}
	unique := keys[:0]
	seen := map[string]bool{}
	for _, key := range keys {
		if !seen[key] {
			seen[key] = true
			unique = append(unique, key)
		}
	}
	return unique, nil
}

func clearConversationKeys(tx *bolt.Tx, id []byte) error {
	var keys []string
	if raw := tx.Bucket(conversationAliases).Get(id); raw != nil {
		if err := json.Unmarshal(raw, &keys); err != nil {
			return err
		}
	}
	for _, key := range keys {
		if string(tx.Bucket(conversationKeys).Get([]byte(key))) == string(id) {
			if err := tx.Bucket(conversationKeys).Delete([]byte(key)); err != nil {
				return err
			}
		}
	}
	return tx.Bucket(conversationAliases).Delete(id)
}
func saveConversationKeys(tx *bolt.Tx, r *Record, keys []string) error {
	id := []byte(r.ID)
	if err := clearConversationKeys(tx, id); err != nil {
		return err
	}
	for _, key := range keys {
		if err := tx.Bucket(conversationKeys).Put([]byte(key), id); err != nil {
			return err
		}
	}
	data, err := json.Marshal(keys)
	if err != nil {
		return err
	}
	if err := tx.Bucket(conversationAliases).Put(id, data); err != nil {
		return err
	}
	if r.RequestID != "" {
		return tx.Bucket(requestRecords).Put([]byte(r.RequestID), id)
	}
	return nil
}

func mergeImageInventory(tx *bolt.Tx, from, to []byte) error {
	return mergeAssetInventory(tx, imageAssets, from, to)
}
func mergeAssetInventory(tx *bolt.Tx, bucket []byte, from, to []byte) error {
	var previous, current []ImageAsset
	if raw := tx.Bucket(bucket).Get(from); raw != nil {
		if err := json.Unmarshal(raw, &previous); err != nil {
			return err
		}
	}
	if raw := tx.Bucket(bucket).Get(to); raw != nil {
		if err := json.Unmarshal(raw, &current); err != nil {
			return err
		}
	}
	seen := map[string]bool{}
	for _, asset := range current {
		seen[asset.ID] = true
	}
	for _, asset := range previous {
		if !seen[asset.ID] {
			current = append(current, asset)
			seen[asset.ID] = true
		}
	}
	if len(current) == 0 {
		return nil
	}
	raw, err := json.Marshal(current)
	if err != nil {
		return err
	}
	return tx.Bucket(bucket).Put(to, raw)
}
