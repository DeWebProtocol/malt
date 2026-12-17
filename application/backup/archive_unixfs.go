package backup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/dewebprotocol/malt-client/unixfs"
	model "github.com/dewebprotocol/malt-client/unixfs/model"
	cid "github.com/ipfs/go-cid"
)

// ArchiveUnixFS saves an ordinary UnixFS tree from a locally verifying reader.
// Both Flat and Rooted use the application's authenticated directory projection.
func ArchiveUnixFS(ctx context.Context, reader unixfs.Reader, root cid.Cid, directory string, protected []string) (string, error) {
	if reader == nil {
		return "", fmt.Errorf("archive requires a verifying UnixFS reader")
	}
	return archiveAt(ctx, directory, root, protected, nil, func(out *os.Root) error {
		return archiveDirectory(ctx, reader, root, "", out)
	})
}

func archiveDirectory(ctx context.Context, reader unixfs.Reader, root cid.Cid, prefix string, out *os.Root) error {
	dir, err := reader.Stat(ctx, root, prefix)
	if err != nil {
		return err
	}
	if dir == nil || dir.Kind != unixfs.StagedKindDirectory {
		return fmt.Errorf("expected a UnixFS directory at %q", prefix)
	}
	for _, entry := range dir.Entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !filepath.IsLocal(entry.Name) || entry.Name == "." || strings.ContainsAny(entry.Name, "/\\\x00") {
			return fmt.Errorf("invalid archive entry %q", entry.Name)
		}
		child := path.Join(prefix, entry.Name)
		switch entry.Type {
		case model.DirectoryEntryTypeDir:
			if err := out.Mkdir(entry.Name, 0o700); err != nil {
				return err
			}
			sub, err := out.OpenRoot(entry.Name)
			if err != nil {
				return err
			}
			err = archiveDirectory(ctx, reader, root, child, sub)
			if err == nil {
				err = syncRoot(sub)
			}
			if err := errors.Join(err, sub.Close()); err != nil {
				return err
			}
		case model.DirectoryEntryTypeFile:
			file, err := out.OpenFile(entry.Name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
			if err != nil {
				return err
			}
			if err := errors.Join(archiveFile(ctx, reader, root, child, file), file.Close()); err != nil {
				return fmt.Errorf("archive %q: %w", child, err)
			}
		default:
			return fmt.Errorf("unsupported entry type %q at %q", entry.Type, child)
		}
	}
	return nil
}

// Bound memory for authenticated List files and fail on incomplete ranges.
func archiveFile(ctx context.Context, reader unixfs.Reader, root cid.Cid, name string, out *os.File) error {
	const window = 4 << 20
	var total uint64
	for offset := uint64(0); ; {
		if err := ctx.Err(); err != nil {
			return err
		}
		part, err := reader.ReadFileRange(ctx, root, name, offset, window)
		if err != nil {
			return err
		}
		if part == nil || part.Offset != offset || part.End < offset || part.End > part.TotalSize ||
			part.End-offset != uint64(len(part.Body)) || (offset > 0 && part.TotalSize != total) ||
			(part.End < part.TotalSize && part.End == offset) {
			return fmt.Errorf("incomplete or inconsistent verified file range")
		}
		if _, err = out.Write(part.Body); err != nil {
			return err
		}
		total, offset = part.TotalSize, part.End
		if offset == total {
			return out.Sync()
		}
	}
}
