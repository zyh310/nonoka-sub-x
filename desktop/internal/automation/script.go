package automation

import (
	"crypto/sha256"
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

type scriptBundle struct {
	id             string
	entryPath      string
	entryRelative  string
	bundledEntry   bool
	files          luaFiles
	userInclude    luaFiles
	bundledInclude luaFiles
	runtime        luaFiles
}

type luaFiles map[string][]byte

func (s *Service) readScriptBundle(path string) (*scriptBundle, error) {
	if s.ensureResources != nil {
		if err := s.ensureResources(); err != nil {
			return nil, err
		}
	}
	if !strings.EqualFold(filepath.Ext(path), ".lua") {
		return nil, errors.New("Automation accepts explicit .lua scripts only; NNK .nonoka-plugin packages are separate")
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve Automation script: %w", err)
	}
	entryPath, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return nil, fmt.Errorf("resolve Automation script: %w", err)
	}
	for parent := entryPath; ; parent = filepath.Dir(parent) {
		if strings.EqualFold(filepath.Ext(parent), ".nonoka-plugin") {
			return nil, errors.New("NNK .nonoka-plugin packages are separate from Lua Automation")
		}
		if filepath.Dir(parent) == parent {
			break
		}
	}
	info, err := os.Stat(entryPath)
	if err != nil {
		return nil, fmt.Errorf("inspect Automation script: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("Automation script must be a regular .lua file")
	}
	root, err := filepath.EvalSymlinks(filepath.Dir(entryPath))
	if err != nil {
		return nil, fmt.Errorf("resolve Automation script directory: %w", err)
	}
	entryRelative, err := filepath.Rel(root, entryPath)
	if err != nil || entryRelative == ".." || strings.HasPrefix(entryRelative, ".."+string(os.PathSeparator)) {
		return nil, errors.New("Automation script must be inside its script directory")
	}
	entryRelative = filepath.ToSlash(entryRelative)
	bundledEntry := false
	if s.bundledAutoload != "" {
		// Both the bundled and user autoload lists mark entries as Autoload.
		// The resolved entry directory identifies the bundled source.
		if bundledAutoload, resolveErr := filepath.EvalSymlinks(s.bundledAutoload); resolveErr == nil {
			bundledEntry = sameScriptPath(root, bundledAutoload)
		}
	}
	files, err := readLuaTree(root, false)
	if err != nil {
		return nil, fmt.Errorf("read Automation script bundle: %w", err)
	}
	if _, ok := files[entryRelative]; !ok {
		return nil, errors.New("Automation script entry was not included in its script bundle")
	}
	userInclude, err := readLuaTree(s.userInclude, true)
	if err != nil {
		return nil, fmt.Errorf("read user Automation includes: %w", err)
	}
	var bundledInclude luaFiles
	if s.bundledInclude != "" {
		bundledInclude, err = readLuaTree(s.bundledInclude, true)
		if err != nil {
			return nil, fmt.Errorf("read bundled Automation includes: %w", err)
		}
	}
	var runtime luaFiles
	if s.runtimeDirectory != "" {
		runtime, err = readLuaTree(filepath.Join(s.runtimeDirectory, "jit"), true)
		if err != nil {
			return nil, fmt.Errorf("read Automation runtime modules: %w", err)
		}
	}
	hash := sha256.New()
	_, _ = fmt.Fprintf(hash, "automation-v2:%q:%q:", scriptPathKey(entryPath), scriptPathKey(entryRelative))
	for _, tree := range []luaFiles{files, userInclude, bundledInclude, runtime} {
		paths := make([]string, 0, len(tree))
		for relative := range tree {
			paths = append(paths, relative)
		}
		sort.Strings(paths)
		_, _ = fmt.Fprintf(hash, "%d:", len(paths))
		for _, relative := range paths {
			contents := tree[relative]
			_, _ = fmt.Fprintf(hash, "%q:%d:", relative, len(contents))
			_, _ = hash.Write(contents)
		}
	}
	return &scriptBundle{
		id: hex.EncodeToString(hash.Sum(nil)), entryPath: entryPath, entryRelative: entryRelative,
		bundledEntry: bundledEntry, files: files, userInclude: userInclude, bundledInclude: bundledInclude, runtime: runtime,
	}, nil
}

func readLuaTree(directory string, optional bool) (luaFiles, error) {
	root, err := os.OpenRoot(directory)
	if optional && errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer root.Close()
	files := make(luaFiles)
	totalBytes := 0
	err = fs.WalkDir(root.FS(), ".", func(relative string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if relative == "." {
			return nil
		}
		if entry.Type()&fs.ModeSymlink != 0 {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if entry.IsDir() {
			if strings.EqualFold(filepath.Ext(entry.Name()), ".nonoka-plugin") {
				return filepath.SkipDir
			}
			return nil
		}
		if !entry.Type().IsRegular() || !strings.EqualFold(filepath.Ext(entry.Name()), ".lua") {
			return nil
		}
		if strings.Count(relative, "/") > 31 {
			return fmt.Errorf("Automation script bundle exceeds the directory depth limit: %s", relative)
		}
		file, readErr := root.Open(filepath.FromSlash(relative))
		if readErr != nil {
			return readErr
		}
		defer file.Close()
		info, readErr := file.Stat()
		if readErr != nil {
			return readErr
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("Automation Lua file must be regular: %s", relative)
		}
		contents, readErr := io.ReadAll(io.LimitReader(file, maxScriptSourceBytes+1))
		if readErr != nil {
			return readErr
		}
		if len(contents) > maxScriptSourceBytes {
			return fmt.Errorf("Automation Lua file exceeds %d bytes: %s", maxScriptSourceBytes, relative)
		}
		if len(contents) != 0 && contents[0] == 0x1b {
			return fmt.Errorf("Automation accepts Lua source, not bytecode: %s", relative)
		}
		totalBytes += len(contents)
		if totalBytes > maxScriptBundleBytes {
			return fmt.Errorf("Automation script bundle exceeds %d bytes", maxScriptBundleBytes)
		}
		if len(files) >= maxScriptFiles {
			return fmt.Errorf("Automation script bundle exceeds %d Lua files", maxScriptFiles)
		}
		files[relative] = contents
		return nil
	})
	if err != nil {
		return nil, err
	}
	return files, nil
}

func (files luaFiles) writeTo(root string) error {
	for relative, contents := range files {
		destination := filepath.Join(root, filepath.FromSlash(relative))
		if err := os.MkdirAll(filepath.Dir(destination), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(destination, contents, 0o600); err != nil {
			return err
		}
	}
	return nil
}
