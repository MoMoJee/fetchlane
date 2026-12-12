package xunlei

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
	"github.com/MoMoJee/fetchlane/internal/httpapi"
)

type Task struct {
	ID       string                     `json:"id"`
	Phase    string                     `json:"phase"`
	Progress json.RawMessage            `json:"progress"`
	Size     flexibleInt                `json:"file_size"`
	Params   map[string]json.RawMessage `json:"params"`
}

type NativeFile struct {
	ID     string      `json:"id"`
	Name   string      `json:"name"`
	Size   flexibleInt `json:"size"`
	Params struct {
		AliasPath string
		RealPath  string
		TaskID    string
	} `json:"params"`
}

type Resource struct {
	Name           string          `json:"name"`
	FileName       string          `json:"file_name"`
	FileSize       json.RawMessage `json:"file_size"`
	FileCount      json.RawMessage `json:"file_count"`
	FileID         string          `json:"file_id"`
	MIMEType       string          `json:"mime_type"`
	TotalFileCount json.RawMessage `json:"total_file_count"`
	SubFileIndex   json.RawMessage `json:"sub_file_index"`
}

func (c *Client) Files(ctx context.Context, parent, kind string) ([]NativeFile, error) {
	_, space, err := c.session(ctx)
	if err != nil {
		return nil, err
	}
	query := url.Values{"space": {space}, "parent_id": {parent}, "limit": {"200"}, "page_token": {""}}
	if kind != "" {
		filter, _ := json.Marshal(map[string]map[string]string{"kind": {"eq": kind}})
		query.Set("filters", string(filter))
	}
	var result []NativeFile
	seen := map[string]bool{}
	for {
		var page struct {
			Files []NativeFile `json:"files"`
			Next  string       `json:"next_page_token"`
		}
		if err := c.invoke(ctx, http.MethodGet, "/drive/v1/files", query, nil, &page, false); err != nil {
			return nil, err
		}
		result = append(result, page.Files...)
		if page.Next == "" {
			return result, nil
		}
		if seen[page.Next] || len(seen) >= 1000 {
			return nil, httpapi.NewProblem(502, "xunlei_pagination", "Xunlei file listing did not terminate")
		}
		seen[page.Next] = true
		query.Set("page_token", page.Next)
	}
}

func (c *Client) CreateFolder(ctx context.Context, parent, name string) (NativeFile, error) {
	_, space, err := c.session(ctx)
	if err != nil {
		return NativeFile{}, err
	}
	if parent == "" || name == "" || strings.ContainsAny(name, "/\\") || name == "." || name == ".." {
		return NativeFile{}, errors.New("invalid attempt folder")
	}
	var out struct {
		File NativeFile `json:"file"`
	}
	err = c.invoke(ctx, http.MethodPost, "/drive/v1/files", nil, map[string]string{"kind": "drive#folder", "parent_id": parent, "name": name, "space": space}, &out, false)
	if err == nil && out.File.ID == "" {
		err = httpapi.NewProblem(502, "xunlei_folder_id", "Xunlei did not return a folder ID")
	}
	return out.File, err
}

func (c *Client) Resolve(ctx context.Context, source string) (json.RawMessage, error) {
	var body json.RawMessage
	err := c.invoke(ctx, http.MethodPost, "/drive/v1/resource/list", nil, map[string]any{"page_size": 100, "urls": []string{source}}, &body, false)
	return body, err
}

func (c *Client) SubmitURL(ctx context.Context, folder, source string, r Resource) (Task, error) {
	_, space, err := c.session(ctx)
	if err != nil {
		return Task{}, err
	}
	if folder == "" || source == "" || r.Name == "" || r.FileName == "" {
		return Task{}, errors.New("incomplete Xunlei resource or destination")
	}
	params := map[string]any{"target": space, "url": source, "parent_folder_id": folder, "mime_type": r.MIMEType, "file_id": r.FileID, "total_file_count": nativeDecimal(r.TotalFileCount, "1"), "sub_file_index": nativeDecimal(r.SubFileIndex, "0")}
	data := map[string]any{"type": "user#download-url", "name": r.Name, "file_name": r.FileName, "file_size": nativeDecimal(r.FileSize, "0"), "space": space, "params": params}
	var out struct {
		Task Task `json:"task"`
	}
	err = c.invoke(ctx, http.MethodPost, "/drive/v1/task", nil, data, &out, false)
	if err == nil && out.Task.ID == "" {
		err = httpapi.NewProblem(502, "xunlei_unconfirmed_submit", "Xunlei did not return a task ID")
	}
	return out.Task, err
}

func (c *Client) Tasks(ctx context.Context) ([]Task, error) {
	_, space, err := c.session(ctx)
	if err != nil {
		return nil, err
	}
	query := url.Values{"space": {space}, "page_token": {""}}
	var result []Task
	seen := map[string]bool{}
	for {
		var page struct {
			Tasks []Task `json:"tasks"`
			Next  string `json:"next_page_token"`
		}
		if err := c.invoke(ctx, http.MethodGet, "/drive/v1/tasks", query, nil, &page, false); err != nil {
			return nil, err
		}
		result = append(result, page.Tasks...)
		if page.Next == "" {
			return result, nil
		}
		if seen[page.Next] || len(seen) >= 1000 {
			return nil, httpapi.NewProblem(502, "xunlei_pagination", "Xunlei task listing did not terminate")
		}
		seen[page.Next] = true
		query.Set("page_token", page.Next)
	}
}

func (c *Client) TaskByID(ctx context.Context, id string) (Task, error) {
	tasks, err := c.Tasks(ctx)
	if err != nil {
		return Task{}, err
	}
	for _, task := range tasks {
		if task.ID == id {
			return task, nil
		}
	}
	return Task{}, downloaders.ErrJobMissing
}

func (c *Client) RequestCancel(ctx context.Context, id string) error {
	if id == "" {
		return errors.New("missing Xunlei task ID")
	}
	_, space, err := c.session(ctx)
	if err != nil {
		return err
	}
	data := map[string]any{"space": space, "type": "user#download-url", "id": id, "set_params": map[string]string{"spec": `{"phase":"delete"}`}}
	return c.invoke(ctx, http.MethodPost, "/method/patch/drive/v1/task", nil, data, nil, true)
}

func nativeDecimal(value json.RawMessage, fallback string) string {
	text := strings.Trim(string(value), `"`)
	if text == "" || text == "null" {
		return fallback
	}
	return text
}
