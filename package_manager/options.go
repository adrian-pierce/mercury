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
	storeRoot := os.Getenv("MCX_STORE")
	if rootOverride != "" {
		root = rootOverride
		storeRoot, err = storeRootForRoot(root, storeRoot)
		if err != nil {
			return nil, nil, err
		}
	}
	manager := NewManager(root, storeRoot)
	manager.ConfineToRoot = rootOverride != ""
	return manager, remaining, nil
}

func storeRootForRoot(root, storeRoot string) (string, error) {
	if storeRoot == "" {
		storeRoot = string(os.PathSeparator) + "mcx"
	}
	root = filepath.Clean(root)

	if filepath.IsAbs(storeRoot) {
		storeRoot = filepath.Clean(storeRoot)
		if pathWithinRoot(root, storeRoot) {
			return storeRoot, nil
		}

		storeRoot = strings.TrimLeft(storeRoot, string(os.PathSeparator))
	}

	joined := filepath.Join(root, storeRoot)
	if !pathWithinRoot(root, joined) {
		return "", fmt.Errorf("store path %q escapes root %q", storeRoot, root)
	}
	return joined, nil
}

func parseRootFlags(arguments []string) ([]string, string, error) {
	remaining := make([]string, 0, len(arguments))
	root := ""
	for argumentIndex := 0; argumentIndex < len(arguments); argumentIndex++ {
		argument := arguments[argumentIndex]
		if argument == "--" {
			remaining = append(remaining, arguments[argumentIndex+1:]...)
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
		root = absoluteRoot
	}
	return remaining, root, nil
}
