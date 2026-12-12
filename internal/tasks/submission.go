package tasks

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
)

// taskSubmission exposes user-entered values without torrent bytes or engine credentials.
type taskSubmission struct {
	Kind              string                     `json:"kind"`
	URL               string                     `json:"url,omitempty"`
	Path              string                     `json:"path,omitempty"`
	FileID            string                     `json:"file_id,omitempty"`
	Name              string                     `json:"name,omitempty"`
	HasExtractionCode bool                       `json:"has_extraction_code,omitempty"`
	SourcePrivate     bool                       `json:"source_private,omitempty"`
	RequestedBackend  string                     `json:"requested_backend,omitempty"`
	Options           map[string]json.RawMessage `json:"options,omitempty"`
}

func (s Service) taskSubmission(ctx context.Context, owner, id string, revealSource bool) (taskSubmission, error) {
	var record taskSubmission
	var sourceJSON, optionsJSON []byte
	err := s.DB.QueryRowContext(ctx, `SELECT json_remove(CAST(source_json AS TEXT),'$.torrent'),requested_backend,options_json FROM tasks WHERE owner_id=? AND id=?`, owner, id).Scan(&sourceJSON, &record.RequestedBackend, &optionsJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return record, missing()
	}
	if err != nil {
		return record, err
	}
	var source struct {
		downloaders.Source
		OriginalURL string `json:"original_url"`
	}
	if err := json.Unmarshal(sourceJSON, &source); err != nil {
		return record, err
	}
	if len(optionsJSON) > 0 {
		if err := json.Unmarshal(optionsJSON, &record.Options); err != nil {
			return record, err
		}
	}
	record.Kind = source.Kind
	code, _ := shareExtractionCode(source.URL, "")
	record.HasExtractionCode = source.Kind == "baidu_share" && (source.ExtractionCode != "" || code != "")
	record.SourcePrivate = !revealSource && (source.URL != "" || source.Path != "" || source.FileID != "" || source.Name != "")
	if revealSource {
		record.URL = source.OriginalURL
		if record.URL == "" {
			record.URL = source.URL
		}
		record.Path, record.FileID, record.Name = source.Path, source.FileID, source.Name
	}
	return record, nil
}
