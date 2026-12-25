//go:build !darwin && !linux

package mcpserver

import "os"

func lockHints(string) (*os.File, error) { return nil, os.ErrInvalid }
