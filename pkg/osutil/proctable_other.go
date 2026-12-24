//go:build !windows && !darwin && !linux

package osutil

import "errors"

// listProcs is not implemented here, so a tree is ended by its group SIGKILL alone.
func listProcs() ([]proc, error) { return nil, errors.ErrUnsupported }
