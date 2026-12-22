package main

import (
	"io"
)

type Manager struct {
	Store         *Store
	Root          string
	Repository    *Repository
	ConfineToRoot bool
	ui            *userInterface
}

func NewManager(root, storeRoot string) *Manager {
	if root == "" {
		root = "/"
	}
	store := NewStore(storeRoot)
	return &Manager{
		Store:      store,
		Root:       root,
		Repository: NewRepository(store.Root),
		ui:         newUserInterface(io.Discard, io.Discard),
	}
}
