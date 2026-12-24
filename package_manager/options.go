package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func managerFromArguments(arguments []string) (*Manager, []string, error) {
	remaining, rootOverride, err := parseRootFlags(arguments)
	if err != nil {
		return nil, nil, err
	}

	root := os.Getenv("MCX_ROOT")
	rootConfigured := root != ""
	if rootOverride != "" {
		if rootConfigured {
			environmentRoot, err := filepath.Abs(root)
			if err != nil {
				return nil, nil, fmt.Errorf("resolve MCX_ROOT %q: %w", root, err)
			}
			if filepath.Clean(environmentRoot) != rootOverride {
				return nil, nil, fmt.Errorf("conflicting MCX_ROOT %q and --root %q", root, rootOverride)
			}
		}
		root = rootOverride
		rootConfigured = true
	}
	if root == "" {
		root = string(os.PathSeparator)
	}
	absoluteRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, nil, fmt.Errorf("resolve root %q: %w", root, err)
	}
	absoluteRoot = filepath.Clean(absoluteRoot)

	// An empty or unset MCX_STORE selects the default store within the selected
	// root. An explicitly absolute store is a host path and must already be
	// within that root; it is never reinterpreted by stripping its leading /.
	storeRoot := os.Getenv("MCX_STORE")
	storeRoot, err = storeRootForRoot(absoluteRoot, storeRoot)
	if err != nil {
		return nil, nil, err
	}

	manager := NewManager(absoluteRoot, storeRoot)
	manager.ConfineToRoot = rootConfigured
	return manager, remaining, nil
}

func storeRootForRoot(root, storeRoot string) (string, error) {
	absoluteRoot, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("resolve root %q: %w", root, err)
	}
	absoluteRoot = filepath.Clean(absoluteRoot)

	if storeRoot == "" {
		storeRoot = "mcx"
	}
	if filepath.IsAbs(storeRoot) {
		storeRoot = filepath.Clean(storeRoot)
		if !pathWithinRoot(absoluteRoot, storeRoot) {
			return "", fmt.Errorf("absolute store path %q is outside root %q", storeRoot, absoluteRoot)
		}
		if storeRoot == absoluteRoot {
			return "", fmt.Errorf("store and install root must be different directories")
		}
		return storeRoot, nil
	}

	joined := filepath.Join(absoluteRoot, storeRoot)
	if !pathWithinRoot(absoluteRoot, joined) {
		return "", fmt.Errorf("store path %q escapes root %q", storeRoot, absoluteRoot)
	}
	if filepath.Clean(joined) == absoluteRoot {
		return "", fmt.Errorf("store and install root must be different directories")
	}
	return filepath.Clean(joined), nil
}

func parseRootFlags(arguments []string) ([]string, string, error) {
	remaining := make([]string, 0, len(arguments))
	root := ""
	for argumentIndex := 0; argumentIndex < len(arguments); argumentIndex++ {
		argument := arguments[argumentIndex]
		if argument == "--" {
			// Keep the terminator so command parsing can distinguish options from
			// package names which happen to begin with a dash.
			remaining = append(remaining, arguments[argumentIndex:]...)
			break
		}

		var value string
		switch {
		case argument == "--root":
			if argumentIndex+1 >= len(arguments) {
				return nil, "", fmt.Errorf("--root requires a directory")
			}
			argumentIndex++
			value = arguments[argumentIndex]
		case strings.HasPrefix(argument, "--root="):
			value = strings.TrimPrefix(argument, "--root=")
		default:
			remaining = append(remaining, argument)
			continue
		}

		if value == "" {
			return nil, "", fmt.Errorf("--root requires a directory")
		}
		absoluteRoot, err := filepath.Abs(value)
		if err != nil {
			return nil, "", fmt.Errorf("resolve root %q: %w", value, err)
		}
		absoluteRoot = filepath.Clean(absoluteRoot)
		if root != "" && root != absoluteRoot {
			return nil, "", fmt.Errorf("conflicting root flags %q and %q", root, absoluteRoot)
		}
		root = absoluteRoot
	}
	return remaining, root, nil
}
