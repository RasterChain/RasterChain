// cgo bindings for the pinned RasterPoW light verifier.
package main

/*
#cgo LDFLAGS: ${SRCDIR}/librasterpow.a
#cgo !windows LDFLAGS: -lstdc++
#cgo windows LDFLAGS: -lc++ -lunwind
#include "raster.h"
*/
import "C"
import "errors"

func rasterEvaluate(height uint64, workID [32]byte, nonce uint64) (mix [32]byte, result [32]byte, err error) {
	if workID == ([32]byte{}) || C.rp_evaluate(C.uint64_t(height), (*C.uint8_t)(&workID[0]), C.uint64_t(nonce), (*C.uint8_t)(&mix[0]), (*C.uint8_t)(&result[0])) != 0 {
		return [32]byte{}, [32]byte{}, errors.New("invalid RasterPoW context")
	}
	return mix, result, nil
}
