package tasks

import (
	"context"
	"errors"
	"io/fs"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
	"github.com/MoMoJee/fetchlane/internal/httpapi"
)

func PublicURLPolicy(allowed []string) func(context.Context, downloaders.Source) error {
	hosts := map[string]bool{}
	for _, name := range allowed {
		hosts[strings.TrimSuffix(strings.ToLower(name), ".")] = true
	}
	return func(ctx context.Context, source downloaders.Source) error {
		if source.Kind != "url" && source.Kind != "baidu_share" {
			return nil
		}
		u, err := url.Parse(source.URL)
		if err != nil || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") || (u.Port() != "" && !(u.Scheme == "https" && u.Port() == "443") && !(u.Scheme == "http" && u.Port() == "80")) {
			return httpapi.NewProblem(403, "source_host", "Download address is outside the allowed policy")
		}
		host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
		if source.Kind == "baidu_share" {
			if host != "pan.baidu.com" && host != "yun.baidu.com" {
				return httpapi.NewProblem(403, "source_host", "Baidu share must use an official Baidu Netdisk host")
			}
			return nil
		}
		if !hosts[host] {
			return httpapi.NewProblem(403, "source_host", "Download host is outside the allowed source list")
		}
		bounded, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		ips, err := net.DefaultResolver.LookupNetIP(bounded, "ip", u.Hostname())
		if err != nil || len(ips) == 0 {
			return httpapi.NewProblem(422, "source_resolution", "Download source could not be resolved")
		}
		for _, ip := range ips {
			if !isPublic(ip) {
				return httpapi.NewProblem(403, "source_address", "Download source resolved to a non-public address")
			}
		}
		return nil
	}
}

func isPublic(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
		return false
	}
	for _, p := range []netip.Prefix{netip.MustParsePrefix("100.64.0.0/10"), netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("198.18.0.0/15"), netip.MustParsePrefix("64:ff9b::/96")} {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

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
