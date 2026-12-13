package baidu

import (
	"context"
	"log/slog"
	"strings"
	"time"
)

const prefetchBatch = 8
const prefetchedLinkLifetime = 2 * time.Minute

type queuedLink struct {
	file  file
	until time.Time
}

func entryID(entry preparedFile) string {
	if entry.StringID != "" {
		return entry.StringID
	}
	return strings.Trim(string(entry.ID), `"`)
}

func (p *parallelEngine) prefetchLinks(ctx context.Context, files []preparedFile, indices []int, ownShare bool, schedule *fileSchedule) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		byID := make(map[string]preparedFile, len(indices))
		ids := make([]string, 0, len(indices))
		for _, i := range indices {
			entry := files[i]
			id := entryID(entry)
			if id == "" || id == "null" || !p.api.inRoot(entry.Path) || (!ownShare && p.api.inTransferInbox(entry.Path)) {
				continue
			}
			if _, duplicate := byID[id]; duplicate {
				continue
			}
			byID[id] = entry
			ids = append(ids, id)
		}
		if len(ids) < 2 {
			return
		}
		started := time.Now()
		metas, err := p.api.filesMetadata(ctx, ids, true)
		slog.Debug("Baidu batched links", "files", len(ids), "returned", len(metas), "duration_ms", time.Since(started).Milliseconds())
		if err != nil {
			return
		} // Missing or refused batch items use the normal per-file API.
		fresh := make(map[string]queuedLink, len(ids))
		seen := make(map[string]bool, len(ids))
		for _, meta := range metas {
			id := fileID(meta)
			if seen[id] {
				delete(fresh, id)
				continue
			}
			seen[id] = true
			entry, requested := byID[id]
			if !requested || !meta.hasSize || (meta.IsDir != nil && *meta.IsDir != 0) || meta.Path != entry.Path || meta.Size != entry.Size ||
				(isMD5(entry.MD5) && isMD5(meta.MD5) && !strings.EqualFold(entry.MD5, meta.MD5)) {
				continue
			}
			if _, err := parseOfficialLink(meta.Link); err == nil {
				fresh[id] = queuedLink{file: meta, until: time.Now().Add(prefetchedLinkLifetime)}
			}
		}
		schedule.linksMu.Lock()
		defer schedule.linksMu.Unlock()
		for id, link := range fresh {
			schedule.links[id] = link
		}
	}()
	return done
}

func (s *fileSchedule) prefetched(entry preparedFile, id string) (file, bool) {
	s.linksMu.Lock()
	defer s.linksMu.Unlock()
	link, found := s.links[id]
	delete(s.links, id)
	if found && link.file.Path == entry.Path && time.Now().Before(link.until) {
		return link.file, true
	}
	return file{}, false
}
