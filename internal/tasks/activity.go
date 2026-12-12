package tasks

import (
	"context"
	"strconv"
)

type downloadActivity struct {
	Downloading int    `json:"downloading"`
	Sampled     int    `json:"sampled"`
	Speed       *int64 `json:"bytes_per_second"`
}

type userUsage struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Used  string `json:"used_bytes"`
	Quota string `json:"quota_bytes"`
}

func (s Service) liveDownloads(ctx context.Context) (downloadActivity, map[string]downloadActivity, error) {
	var total downloadActivity
	rates := make(map[string]downloadActivity)
	rows, err := s.DB.QueryContext(ctx, `SELECT backend,count(*),count(current_speed),COALESCE(sum(current_speed),0) FROM (SELECT backend, CASE WHEN sample_at>=unixepoch()-15 THEN speed_bps END AS current_speed FROM tasks WHERE state='running') GROUP BY backend`)
	if err != nil {
		return total, nil, err
	}
	defer rows.Close()
	var sum int64
	for rows.Next() {
		var backend string
		var activity downloadActivity
		var speed int64
		if err := rows.Scan(&backend, &activity.Downloading, &activity.Sampled, &speed); err != nil {
			return total, nil, err
		}
		if activity.Sampled > 0 {
			activity.Speed = &speed
		}
		rates[backend] = activity
		total.Downloading += activity.Downloading
		total.Sampled += activity.Sampled
		sum += speed
	}
	if total.Downloading == 0 || total.Sampled > 0 {
		total.Speed = &sum
	}
	return total, rates, rows.Err()
}

func (s Service) topUserUsage(ctx context.Context) ([]userUsage, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT u.id,u.display_name,sum(f.bytes) AS used,COALESCE(p.quota_bytes,?) FROM files f JOIN users u ON u.id=f.owner_id LEFT JOIN user_policies p ON p.user_id=u.id GROUP BY u.id HAVING used>0 ORDER BY used DESC,u.id LIMIT 5`, s.QuotaBytes)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]userUsage, 0, 5)
	for rows.Next() {
		var item userUsage
		var used, quota int64
		if err := rows.Scan(&item.ID, &item.Name, &used, &quota); err != nil {
			return nil, err
		}
		item.Used, item.Quota = strconv.FormatInt(used, 10), strconv.FormatInt(quota, 10)
		items = append(items, item)
	}
	return items, rows.Err()
}
