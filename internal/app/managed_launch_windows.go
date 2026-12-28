//go:build windows

package app

import "errors"

func ExecManagedChild([]string) error { return errors.ErrUnsupported }
