//go:build linux && cgo

package memdiag

/*
#include <malloc.h>

static void memdiag_mallinfo(long long *inuse, long long *freed, long long *mmapped) {
#if defined(__GLIBC__) && (__GLIBC__ > 2 || (__GLIBC__ == 2 && __GLIBC_MINOR__ >= 33))
	struct mallinfo2 m = mallinfo2();
#else
	struct mallinfo m = mallinfo();
#endif
	*inuse = (long long)m.uordblks + (long long)m.hblkhd;
	*freed = (long long)m.fordblks;
	*mmapped = (long long)m.hblkhd;
}
*/
import "C"

import "whats-gtk/internal/memdiag/memstat"

func readMalloc() memstat.Malloc {
	var inuse, freed, mmapped C.longlong
	C.memdiag_mallinfo(&inuse, &freed, &mmapped)
	return memstat.Malloc{InUse: int64(inuse), Free: int64(freed), Mmap: int64(mmapped)}
}
