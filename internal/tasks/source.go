package tasks

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

func (s Service) scratchUsage() (int64, error) {
	used, err := s.measureStaging(ssdVolume)
	return used.total, err
}

func (s Service) measureStaging(volume string) (stagingUsage, error) {
	used := stagingUsage{byFolder: make(map[string]int64)}
	roots := []string{s.SSD}
	if volume == raidVolume {
		roots[0] = s.RAID
	}
	for _, e := range s.Engines {
		if volume == raidVolume {
			if e.RAIDAdapter != nil && e.RAIDLocalRoot != "" {
				roots = append(roots, e.RAIDLocalRoot)
			}
		} else if e.Adapter != nil && e.LocalRoot != "" {
			roots = append(roots, e.LocalRoot)
		}
	}
	var resolved []string
	for _, configured := range roots {
		root, err := filepath.EvalSymlinks(configured)
		if err != nil {
			return used, err
		}
		root, err = filepath.Abs(root)
		if err != nil {
			return used, err
		}
		resolved = append(resolved, root)
	}
	slices.Sort(resolved)
	var visited []string
	for _, root := range resolved {
		duplicate := false
		for _, prior := range visited {
			if rel, err := filepath.Rel(prior, root); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
				duplicate = true
				break
			}
		}
		if duplicate {
			continue
		}
		visited = append(visited, root)
		if err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			if entry.Type().IsRegular() {
				info, err := entry.Info()
				if errors.Is(err, os.ErrNotExist) {
					return nil
				}
				if err != nil {
					return err
				}
				used.total += info.Size()
				for dir := filepath.Dir(path); dir != root; dir = filepath.Dir(dir) {
					name := filepath.Base(dir)
					if opaqueID.MatchString(strings.TrimPrefix(name, "zip-")) {
						used.byFolder[name] += info.Size()
						break
					}
				}
			}
			return nil
		}); err != nil {
			return used, err
		}
	}
	return used, nil
}

// Read the private folder when the backend provides no reliable byte counter.
func (s Service) attemptStagingUsage(w work) (int64, error) {
	if !opaqueID.MatchString(w.attempt) {
		return 0, errors.New("invalid attempt ID")
	}
	staging, _, err := s.stagingRoot(w.backend, w.volume, w.mapping)
	if err != nil {
		return 0, err
	}
	root, err := os.OpenRoot(staging)
	if err != nil {
		return 0, err
	}
	defer root.Close()
	var used int64
	err = fs.WalkDir(root.FS(), w.attempt, func(_ string, entry fs.DirEntry, err error) error {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if entry.Type().IsRegular() {
			info, err := entry.Info()
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			used += info.Size()
		}
		return nil
	})
	return used, err
}
