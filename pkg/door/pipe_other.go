//go:build !windows

package door

// Added in this fork of Gopeed (27 December 2026).

import "errors"

// PipeName does not exist outside Windows: neither does Tether on a PC.
func PipeName() (string, error) { return "", errors.ErrUnsupported }

func (door *Door) listen(string, patience) (closer, error) { return nil, errors.ErrUnsupported }
