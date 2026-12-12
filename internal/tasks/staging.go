package tasks

import (
	"crypto/sha256"
	"fmt"
	"path/filepath"

	"github.com/MoMoJee/fetchlane/internal/httpapi"
)

const (
	ssdVolume  = "ssd"
	raidVolume = "raid"
)

func stagingVolume(volume string) string {
	if volume == "" {
		return ssdVolume
	}
	return volume
}

func (s Service) stagingRoot(backend, volume, expected string) (string, string, error) {
	volume = stagingVolume(volume)
	local, remote := s.SSD, ""
	if volume == raidVolume {
		local = ""
	}
	for _, e := range s.Engines {
		if e.ID != backend {
			continue
		}
		if volume == raidVolume {
			if s.RAID == "" || s.RAIDBytes <= 0 || e.RAIDAdapter == nil || e.RAIDLocalRoot == "" {
				return "", "", httpapi.NewProblem(503, "raid_unavailable", "Recorded RAID staging mapping is unavailable")
			}
			local, remote = e.RAIDLocalRoot, e.RAIDRemoteRoot
		} else {
			remote = e.RemoteRoot
			if e.LocalRoot != "" {
				local = e.LocalRoot
			}
		}
		break
	}
	if volume == raidVolume && local == "" {
		return "", "", httpapi.NewProblem(503, "raid_unavailable", "Recorded RAID staging mapping is unavailable")
	}
	local, err := filepath.EvalSymlinks(local)
	if err != nil {
		return "", "", err
	}
	local, err = filepath.Abs(local)
	if err != nil {
		return "", "", err
	}
	mapping := fmt.Sprintf("%x", sha256.Sum256([]byte(volume+"\x00"+local+"\x00"+remote)))
	if expected != "" && mapping != expected {
		return "", "", httpapi.NewProblem(503, "staging_mapping_changed", "Recorded staging mapping differs from the current configuration")
	}
	return local, mapping, nil
}

func (s Service) checkAttemptStorage(volume string) error {
	if s.StorageMountCheck != nil {
		return s.StorageMountCheck(stagingVolume(volume) == raidVolume)
	}
	if s.StorageCheck != nil {
		return s.StorageCheck()
	}
	return nil
}
