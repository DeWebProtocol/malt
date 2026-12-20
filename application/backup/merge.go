package backup

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

type treeNode struct {
	Kind     string
	Mode     fs.FileMode
	Modified int64
	Digest   string
	Link     string
	Source   string
}

// mergePlaintextTrees performs a conservative file-level three-way merge.
// Independent paths and one-sided changes merge automatically. Concurrent
// changes to the same path remain explicit conflicts; line-oriented content
// merging is deliberately left to the user's chosen merge tool.
func mergePlaintextTrees(ctx context.Context, base, local, remote, destination string) ([]string, error) {
	return mergeTrees(ctx, base, local, remote, destination, false)
}

// mergeForResolution preserves independent edits in the editable checkout.
// Unresolved paths start with the local version, including local deletions.
func mergeForResolution(ctx context.Context, base, local, remote, destination string) ([]string, error) {
	return mergeTrees(ctx, base, local, remote, destination, true)
}

func mergeTrees(ctx context.Context, base, local, remote, destination string, prepareResolution bool) ([]string, error) {
	baseNodes, err := scanPlaintextTree(ctx, base)
	if err != nil {
		return nil, fmt.Errorf("scan merge base: %w", err)
	}
	localNodes, err := scanPlaintextTree(ctx, local)
	if err != nil {
		return nil, fmt.Errorf("scan local candidate: %w", err)
	}
	remoteNodes, err := scanPlaintextTree(ctx, remote)
	if err != nil {
		return nil, fmt.Errorf("scan remote candidate: %w", err)
	}
	paths := make(map[string]struct{}, len(baseNodes)+len(localNodes)+len(remoteNodes))
	for path := range baseNodes {
		paths[path] = struct{}{}
	}
	for path := range localNodes {
		paths[path] = struct{}{}
	}
	for path := range remoteNodes {
		paths[path] = struct{}{}
	}
	selected := make(map[string]*treeNode, len(paths))
	disputed := make(map[string]bool)
	ordered := make([]string, 0, len(paths))
	for path := range paths {
		ordered = append(ordered, path)
		baseNode := baseNodes[path]
		localNode := localNodes[path]
		remoteNode := remoteNodes[path]
		switch {
		case sameTreeNode(localNode, remoteNode):
			selected[path] = localNode
		case sameTreeNode(localNode, baseNode):
			selected[path] = remoteNode
		case sameTreeNode(remoteNode, baseNode):
			selected[path] = localNode
		default:
			disputed[path] = true
			selected[path] = localNode
		}
	}

	// A directory compares equal even when its children differ. A deletion
	// or type change can therefore orphan a selected child. Propagate these
	// conflicts up to the outermost missing directory before writing files.
	// Sorting by path puts each parent before its descendants.
	sort.Strings(ordered)
	for i := len(ordered) - 1; i >= 0; i-- {
		path := ordered[i]
		if selected[path] == nil && !disputed[path] {
			continue
		}
		parent := filepath.Dir(path)
		if parent != "." && (selected[parent] == nil || selected[parent].Kind != "dir") {
			disputed[parent] = true
		}
	}
	var conflicts []string
	keepLocal := make(map[string]bool)
	for _, path := range ordered {
		if keepLocal[filepath.Dir(path)] {
			keepLocal[path] = true
			selected[path] = localNodes[path]
			continue
		}
		if disputed[path] {
			conflicts = append(conflicts, filepath.ToSlash(path))
			selected[path] = localNodes[path]
			// A structural conflict owns its entire subtree, including
			// unchanged siblings that a remote deletion would remove.
			l, r := localNodes[path], remoteNodes[path]
			keepLocal[path] = l == nil || l.Kind != "dir" || r == nil || r.Kind != "dir"
		}
	}
	sort.Strings(conflicts)
	if len(conflicts) != 0 && !prepareResolution {
		return conflicts, nil
	}
	if err := os.MkdirAll(destination, 0o700); err != nil {
		return nil, err
	}
	for _, relative := range ordered {
		if selected[relative] == nil {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		node := selected[relative]
		target := filepath.Join(destination, relative)
		switch node.Kind {
		case "dir":
			if err := os.Mkdir(target, node.Mode.Perm()); err != nil && !os.IsExist(err) {
				return nil, err
			}
		case "file":
			if err := copyMergeFile(node.Source, target, node.Mode.Perm()); err != nil {
				return nil, err
			}
		case "symlink":
			if err := os.Symlink(node.Link, target); err != nil {
				return nil, err
			}
		default:
			return nil, fmt.Errorf("unsupported merge node kind %q", node.Kind)
		}
	}
	return conflicts, nil
}

func scanPlaintextTree(ctx context.Context, root string) (map[string]*treeNode, error) {
	result := map[string]*treeNode{}
	if root == "" {
		return result, nil
	}
	info, err := os.Lstat(root)
	// A missing input is not a user's decision to delete every file. An
	// intentionally empty result is represented by an existing directory.
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, fmt.Errorf("merge snapshot root is not a safe directory")
	}
	err = filepath.WalkDir(root, func(current string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if current == root {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		relative, err := filepath.Rel(root, current)
		if err != nil {
			return err
		}
		info, err := os.Lstat(current)
		if err != nil {
			return err
		}
		node := &treeNode{Mode: info.Mode(), Source: current}
		switch {
		case info.IsDir():
			node.Kind = "dir"
		case info.Mode().IsRegular():
			node.Kind = "file"
			file, err := os.Open(current)
			if err != nil {
				return err
			}
			hash := sha256.New()
			_, copyErr := io.Copy(hash, &contextReader{ctx: ctx, reader: file})
			closeErr := file.Close()
			if copyErr != nil {
				return copyErr
			}
			if closeErr != nil {
				return closeErr
			}
			node.Digest = hex.EncodeToString(hash.Sum(nil))
		case info.Mode()&os.ModeSymlink != 0:
			node.Kind = "symlink"
			node.Link, err = os.Readlink(current)
			if err != nil {
				return err
			}
		default:
			return fmt.Errorf("unsupported filesystem object in merge: %s", current)
		}
		result[relative] = node
		return nil
	})
	return result, err
}

func sameTreeNode(left, right *treeNode) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return left.Kind == right.Kind &&
		left.Mode.Perm() == right.Mode.Perm() &&
		left.Digest == right.Digest &&
		left.Link == right.Link
}

func (s *PlanService) sameWorkingTree(ctx context.Context, left, right string) (bool, error) {
	view, err := s.liveProjection(ctx, left)
	if err != nil {
		return false, err
	}
	root, _, err := openPinnedSource(left)
	if err != nil {
		return false, err
	}
	defer root.Close()
	leftNodes, err := scanManagedNodes(ctx, root, view.omitted)
	if err != nil {
		return false, err
	}
	rightNodes, err := scanPlaintextTree(ctx, right)
	if err != nil {
		return false, err
	}
	if len(leftNodes) != len(rightNodes) {
		return false, nil
	}
	for path, leftNode := range leftNodes {
		if s.plan.Plain() && rightNodes[path] != nil && leftNode.Kind == rightNodes[path].Kind {
			rightNodes[path].Mode = leftNode.Mode
		}
		if !sameTreeNode(leftNode, rightNodes[path]) {
			return false, nil
		}
	}
	return true, nil
}

func copyPlaintextTree(ctx context.Context, source, destination string) error {
	conflicts, err := mergePlaintextTrees(ctx, source, source, source, destination)
	if err != nil {
		return err
	}
	if len(conflicts) != 0 {
		return fmt.Errorf("copying a stable plaintext tree unexpectedly conflicted at %s", strings.Join(conflicts, ", "))
	}
	return nil
}

func plaintextContentFingerprint(ctx context.Context, root string) (string, error) {
	nodes, err := scanPlaintextTree(ctx, root)
	if err != nil {
		return "", err
	}
	return plaintextNodeFingerprint(nodes), nil
}

func plaintextContentFingerprintRoot(ctx context.Context, parent *os.Root, relative string) (string, error) {
	if parent == nil || relative == "" {
		return "", fmt.Errorf("rooted plaintext fingerprint request is incomplete")
	}
	root, err := parent.OpenRoot(relative)
	if err != nil {
		return "", err
	}
	defer root.Close()
	nodes, err := scanPlaintextRoot(ctx, root)
	if err != nil {
		return "", err
	}
	return plaintextNodeFingerprint(nodes), nil
}

func scanPlaintextRoot(ctx context.Context, root *os.Root) (map[string]*treeNode, error) {
	return scanManagedNodes(ctx, root, nil)
}

func scanManagedNodes(ctx context.Context, root *os.Root, omitted map[string]bool) (map[string]*treeNode, error) {
	result := map[string]*treeNode{}
	var walk func(string) error
	walk = func(directoryPath string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := directoryPath
		if name == "" {
			name = "."
		}
		directory, err := root.Open(name)
		if err != nil {
			return err
		}
		children, readErr := directory.ReadDir(-1)
		closeErr := directory.Close()
		if readErr != nil || closeErr != nil {
			return errors.Join(readErr, closeErr)
		}
		sort.Slice(children, func(i, j int) bool { return children[i].Name() < children[j].Name() })
		for _, child := range children {
			relative := child.Name()
			if directoryPath != "" {
				relative = filepath.Join(directoryPath, relative)
			}
			if omitted[filepath.ToSlash(relative)] {
				continue
			}
			info, err := root.Lstat(relative)
			if err != nil {
				return err
			}
			node := &treeNode{Mode: info.Mode(), Modified: info.ModTime().UnixNano()}
			switch {
			case info.IsDir():
				node.Kind = "dir"
				if err := walk(relative); err != nil {
					return err
				}
			case info.Mode().IsRegular():
				node.Kind = "file"
				file, err := root.Open(relative)
				if err != nil {
					return err
				}
				opened, statErr := file.Stat()
				if statErr != nil || !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
					_ = file.Close()
					if statErr != nil {
						return statErr
					}
					return fmt.Errorf("plaintext tree file changed while opened: %s", relative)
				}
				hash := sha256.New()
				_, copyErr := io.Copy(hash, &contextReader{ctx: ctx, reader: file})
				closeErr := file.Close()
				if copyErr != nil || closeErr != nil {
					return errors.Join(copyErr, closeErr)
				}
				node.Digest = hex.EncodeToString(hash.Sum(nil))
			case info.Mode()&os.ModeSymlink != 0:
				node.Kind = "symlink"
				node.Link, err = root.Readlink(relative)
				if err != nil {
					return err
				}
			default:
				return fmt.Errorf("unsupported filesystem object in rooted plaintext tree: %s", relative)
			}
			result[relative] = node
		}
		return nil
	}
	return result, walk("")
}

func plaintextNodeFingerprint(nodes map[string]*treeNode) string {
	paths := make([]string, 0, len(nodes))
	for path := range nodes {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	hash := sha256.New()
	for _, path := range paths {
		node := nodes[path]
		writeMergeField(hash, []byte(filepath.ToSlash(path)))
		writeMergeField(hash, []byte(node.Kind))
		var mode [4]byte
		binary.BigEndian.PutUint32(mode[:], uint32(node.Mode.Perm()))
		_, _ = hash.Write(mode[:])
		writeMergeField(hash, []byte(node.Digest))
		writeMergeField(hash, []byte(node.Link))
	}
	return "sha256:" + hex.EncodeToString(hash.Sum(nil))
}

func writeMergeField(writer io.Writer, value []byte) {
	var length [8]byte
	binary.BigEndian.PutUint64(length[:], uint64(len(value)))
	_, _ = writer.Write(length[:])
	_, _ = writer.Write(value)
}

func copyMergeFile(source, target string, mode fs.FileMode) error {
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer input.Close()
	info, err := input.Stat()
	if err != nil {
		return err
	}
	output, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(output, input); err != nil {
		_ = output.Close()
		return err
	}
	if err := output.Sync(); err != nil {
		_ = output.Close()
		return err
	}
	if err := output.Close(); err != nil {
		return err
	}
	// Do not turn unchanged files into metadata edits just by copying
	// through the conflict workspace.
	return os.Chtimes(target, info.ModTime(), info.ModTime())
}
