package transport

import (
	"syscall"
	"unsafe"
)

// adapterInfo maps interface index to description and gateway, from
// GetAdaptersInfo (IPv4 adapters; the index matches net.Interface.Index).
func adapterInfo() map[int]nicInfo {
	size := uint32(16 << 10)
	for i := 0; i < 3; i++ {
		buf := make([]byte, size)
		ai := (*syscall.IpAdapterInfo)(unsafe.Pointer(&buf[0]))
		err := syscall.GetAdaptersInfo(ai, &size)
		if err == syscall.ERROR_BUFFER_OVERFLOW {
			continue
		}
		if err != nil {
			return nil
		}
		out := map[int]nicInfo{}
		for ; ai != nil; ai = ai.Next {
			gw := cstr(ai.GatewayList.IpAddress.String[:])
			out[int(ai.Index)] = nicInfo{
				desc:    cstr(ai.Description[:]),
				gateway: gw != "" && gw != "0.0.0.0",
			}
		}
		return out
	}
	return nil
}

func cstr(b []byte) string {
	for i, c := range b {
		if c == 0 {
			return string(b[:i])
		}
	}
	return string(b)
}
