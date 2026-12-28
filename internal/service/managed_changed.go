package service

import "errors"

var ErrManagedChanged = errors.New("managed Session changed or is unavailable; refresh and select it again")
