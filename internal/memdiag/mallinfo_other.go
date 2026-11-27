//go:build !linux || !cgo

package memdiag

import "whats-gtk/internal/memdiag/memstat"

func readMalloc() memstat.Malloc { return memstat.Malloc{} }
