package recorder

import (
	"encoding/json"
	"fmt"
	"strings"
)

const inlinePrefix = "recorder-inline:"
const partialHistoryWarning = "会话回放达到 max_body_bytes。已优先保留原有开头及最新一轮；省略范围在会话中标出。"

func inlineID(value string) string {
	if id, ok := strings.CutPrefix(value, inlinePrefix); ok && validSHA256(id) {
		return id
	}
	return ""
}

// Keep originals in the existing content-addressed body store. The transcript
// needs just their IDs, while matching still uses the legacy context digest.
func compactInline(messages []Message, sources map[string]string, newMessages bool) {
	for i := range messages {
		m := &messages[i]
		if newMessages {
			m.ContextFingerprint, m.contextID, m.OmittedMessages = "", "", 0
		}
		replace := func(url *string, id func() string) {
			if newMessages && strings.HasPrefix(*url, inlinePrefix) {
				*url = ""
			}
			if !strings.HasPrefix(*url, "data:") {
				return
			}
			if m.ContextFingerprint == "" {
				m.ContextFingerprint = cachedContextID(m)
			}
			key := inlinePrefix + id()
			sources[key] = *url
			*url = key
		}
		for j := range m.Images {
			img := &m.Images[j]
			replace(&img.URL, func() string { return imageID(img.URL) })
		}
		for j := range m.Files {
			file := &m.Files[j]
			replace(&file.URL, func() string { return fileID(*file) })
		}
	}
}

func retainInline(r *Record, messages []Message, sources map[string]string, origins ...*storedRecord) {
	r.inlineBodies, r.inlineSources = nil, nil
	retain := func(ref string) {
		if inlineID(ref) == "" {
			return
		}
		for _, origin := range origins {
			if origin == nil {
				continue
			}
			if manifest, ok := origin.Bodies[ref]; ok {
				if r.inlineBodies == nil {
					r.inlineBodies = map[string]bodyManifest{}
				}
				r.inlineBodies[ref] = manifest
				return
			}
		}
		if source, ok := sources[ref]; ok {
			if r.inlineSources == nil {
				r.inlineSources = map[string]string{}
			}
			r.inlineSources[ref] = source
		}
	}
	for _, m := range messages {
		for _, img := range m.Images {
			retain(img.URL)
		}
		for _, file := range m.Files {
			retain(file.URL)
		}
	}
}

func historyGap(count int) Message {
	return Message{Role: "system", Kind: "history_gap", Content: fmt.Sprintf("此处有 %d 条消息未完整保留", count), OmittedMessages: count}
}

// The sizing pass keeps no serialized copy of a message larger than the
// budget. Keep a contiguous prefix of the prior history, then the newest
// suffix. Existing gap markers carry their counts across later updates.
func boundedHistory(messages []Message, latest, limit int) (string, []Message, error) {
	entries := make([][]byte, len(messages))
	total := 2
	for i, m := range messages {
		if len(m.Content) < limit {
			data, err := json.Marshal(m)
			if err != nil {
				return "", nil, err
			}
			entries[i] = data
			total += len(data) + 1
		} else {
			total += limit + 1
		}
	}
	if len(messages) > 0 {
		total--
	}
	build := func(entries [][]byte, size int) string {
		var history strings.Builder
		history.Grow(size)
		history.WriteByte('[')
		for i, entry := range entries {
			if i > 0 {
				history.WriteByte(',')
			}
			history.Write(entry)
		}
		history.WriteByte(']')
		return history.String()
	}
	if total <= limit {
		return build(entries, total), messages, nil
	}

	// Reserve enough for the marker even if the omitted count grows to the
	// maximum representable int.
	marker, _ := json.Marshal(historyGap(int(^uint(0) >> 1)))
	budget := limit - len(marker) - 2
	end := len(messages)
	for end > latest && len(entries[end-1]) > 0 && len(entries[end-1])+1 <= budget {
		end--
		budget -= len(entries[end]) + 1
	}
	// If even the last message cannot fit, retain a short observed excerpt
	// when it is text. The separately stored original remains available.
	partial := false
	if end == len(messages) && end > latest {
		excerpt := messages[end-1]
		if len(excerpt.Content) > 0 {
			excerpt.ContextFingerprint, excerpt.contextID = "", ""
			excerpt.Images, excerpt.Files = nil, nil
			excerpt.Content = strings.ToValidUTF8(excerpt.Content[:min(len(excerpt.Content), max(0, budget/8))], "")
			if excerpt.Content != "" {
				excerpt.Content += "…"
				entry, err := json.Marshal(excerpt)
				if err != nil {
					return "", nil, err
				}
				if len(entry)+1 <= budget {
					end--
					messages[end], entries[end] = excerpt, entry
					budget -= len(entry) + 1
					partial = true
				}
			}
		}
	}

	start := 0
	for start < end && len(entries[start]) > 0 && len(entries[start])+1 <= budget {
		budget -= len(entries[start]) + 1
		start++
	}
	omitted := 0
	if partial {
		omitted++
	}
	for start > 0 && messages[start-1].OmittedMessages > 0 {
		start--
	}
	for _, m := range messages[start:end] {
		omitted += max(1, m.OmittedMessages)
	}
	gap := historyGap(omitted)
	data, err := json.Marshal(gap)
	if err != nil {
		return "", nil, err
	}
	if len(data)+2 > limit {
		return "[]", nil, nil
	}
	selected := make([][]byte, 0, start+1+len(entries)-end)
	selected = append(selected, entries[:start]...)
	selected = append(selected, data)
	selected = append(selected, entries[end:]...)
	kept := append(messages[:start:start], gap)
	kept = append(kept, messages[end:]...)
	size := 1
	for _, entry := range selected {
		size += len(entry) + 1
	}
	return build(selected, size), kept, nil
}
