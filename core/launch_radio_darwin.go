//go:build darwin && cgo

package core

/*
#cgo LDFLAGS: -framework CoreWLAN -framework Foundation
#include <stdlib.h>
int moleRadio(const char *ifname, int *channel, int *band, int *width);
*/
import "C"
import "unsafe"

func startupRadio(ifname string) (string, bool) {
	name := C.CString(ifname)
	defer C.free(unsafe.Pointer(name))
	var channel, band, width C.int
	switch C.moleRadio(name, &channel, &band, &width) {
	case 0:
		return "", true // confirmed wired interface
	case 1:
		sig := radioSignature(int(channel), int(band), int(width))
		return sig, sig != ""
	default:
		return "", false
	}
}
