package snapshot

import (
	"bytes"
	"strings"

	"github.com/dhjohan/skewdeploy/internal/domain"
)

type treeEntry struct {
	Mode string
	Type string
	OID  string
	Path string
}

func splitNUL(data []byte) [][]byte {
	if len(data) == 0 {
		return nil
	}
	parts := bytes.Split(data, []byte{0})
	if len(parts) > 0 && len(parts[len(parts)-1]) == 0 {
		parts = parts[:len(parts)-1]
	}
	return parts
}

func parseLsTree(data []byte) ([]treeEntry, error) {
	records := splitNUL(data)
	entries := make([]treeEntry, 0, len(records))
	for _, record := range records {
		if len(record) == 0 {
			continue
		}
		tab := bytes.IndexByte(record, '\t')
		if tab < 0 {
			return nil, &Error{Kind: domain.ErrorKindMalformedOutput, Op: opGitLsTree, Detail: "missing path separator"}
		}
		header := string(record[:tab])
		rawPath := string(record[tab+1:])
		fields := strings.Fields(header)
		if len(fields) != 3 {
			return nil, &Error{Kind: domain.ErrorKindMalformedOutput, Op: opGitLsTree, Detail: "malformed tree entry header"}
		}
		path, err := domain.NormalizeRepoPath(rawPath)
		if err != nil {
			return nil, &Error{Kind: domain.ErrorKindPathEscape, Op: opGitLsTree, Detail: "unsafe tree path", Err: err}
		}
		entries = append(entries, treeEntry{Mode: fields[0], Type: fields[1], OID: fields[2], Path: path})
	}
	return entries, nil
}

// parseLsFilesStage returns path -> mode for tracked index entries.
func parseLsFilesStage(data []byte) (map[string]string, error) {
	records := splitNUL(data)
	modes := make(map[string]string, len(records))
	for _, record := range records {
		if len(record) == 0 {
			continue
		}
		tab := bytes.IndexByte(record, '\t')
		if tab < 0 {
			return nil, &Error{Kind: domain.ErrorKindMalformedOutput, Op: opGitLsFiles, Detail: "missing path separator"}
		}
		header := string(record[:tab])
		rawPath := string(record[tab+1:])
		fields := strings.Fields(header)
		if len(fields) < 2 {
			return nil, &Error{Kind: domain.ErrorKindMalformedOutput, Op: opGitLsFiles, Detail: "malformed stage entry header"}
		}
		path, err := domain.NormalizeRepoPath(rawPath)
		if err != nil {
			return nil, &Error{Kind: domain.ErrorKindPathEscape, Op: opGitLsFiles, Detail: "unsafe index path", Err: err}
		}
		modes[path] = fields[0]
	}
	return modes, nil
}

func parseLsFilesPaths(data []byte) ([]string, error) {
	records := splitNUL(data)
	paths := make([]string, 0, len(records))
	for _, record := range records {
		if len(record) == 0 {
			continue
		}
		path, err := domain.NormalizeRepoPath(string(record))
		if err != nil {
			return nil, &Error{Kind: domain.ErrorKindPathEscape, Op: opGitLsFiles, Detail: "unsafe candidate path", Err: err}
		}
		paths = append(paths, path)
	}
	return paths, nil
}
