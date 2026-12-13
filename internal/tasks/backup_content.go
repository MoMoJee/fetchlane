package tasks

import (
	"io"
	"os"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
)

// OpenBackupContent opens one offline catalog entry through the same integrity
// checks used by HTTP retrieval and ZIP. The backup caller supplies ownership
// and size from the published row, and must stop writers for the full copy.
func OpenBackupContent(root *os.Root, path, task, owner string, size int64, digest string) (io.ReadCloser, error) {
	content, err := openStoredFile(root, path, task, owner, size, digest)
	if err != nil {
		return nil, err
	}
	if file, ordinary := content.(*os.File); ordinary {
		info, err := file.Stat()
		if err != nil {
			file.Close()
			return nil, err
		}
		if !info.Mode().IsRegular() || info.Size() != size || digest == "" {
			file.Close()
			return nil, downloaders.ErrInvalidOutput
		}
	}
	return content, nil
}
