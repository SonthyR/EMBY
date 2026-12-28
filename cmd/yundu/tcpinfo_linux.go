//go:build linux

package main

import (
	"math"
	"net"
	"syscall"

	"golang.org/x/sys/unix"
)

type tcpStreamMetrics struct {
	TotalRetrans    uint64
	DataSegsOut     uint64
	RTTMs           int
	DeliveryRateBps int64
	BusyTimeUs      uint64
	RwndLimitedUs   uint64
}

func unwrapSyscallConn(conn net.Conn) interface {
	SyscallConn() (syscall.RawConn, error)
} {
	cur := conn
	for i := 0; i < 8 && cur != nil; i++ {
		if sc, ok := cur.(interface {
			SyscallConn() (syscall.RawConn, error)
		}); ok {
			return sc
		}
		unwrapper, ok := cur.(interface{ NetConn() net.Conn })
		if !ok {
			break
		}
		next := unwrapper.NetConn()
		if next == cur {
			break
		}
		cur = next
	}
	return nil
}

// readTCPStreamMetrics reads Linux TCP_INFO delivery/retransmit/rwnd_limited counters
// from a live TCP or TLS-over-TCP connection without generating any probe traffic.
func readTCPStreamMetrics(conn net.Conn) (tcpStreamMetrics, bool) {
	sc := unwrapSyscallConn(conn)
	if sc == nil {
		return tcpStreamMetrics{}, false
	}
	rawConn, err := sc.SyscallConn()
	if err != nil {
		return tcpStreamMetrics{}, false
	}
	var out tcpStreamMetrics
	var ctrlErr error
	var ok bool
	if err := rawConn.Control(func(fd uintptr) {
		if fd > math.MaxInt {
			ctrlErr = unix.EINVAL
			return
		}
		info, getErr := unix.GetsockoptTCPInfo(int(fd), unix.IPPROTO_TCP, unix.TCP_INFO)
		if getErr != nil || info == nil {
			ctrlErr = getErr
			return
		}
		out.TotalRetrans = uint64(info.Total_retrans)
		if info.Data_segs_out > 0 {
			out.DataSegsOut = uint64(info.Data_segs_out)
		} else {
			out.DataSegsOut = uint64(info.Segs_out)
		}
		if info.Rtt > 0 {
			ms := (uint64(info.Rtt) + 500) / 1000
			if ms > uint64(math.MaxInt32) {
				out.RTTMs = math.MaxInt32
			} else {
				out.RTTMs = int(ms)
			}
			if out.RTTMs == 0 {
				out.RTTMs = 1
			}
		} else {
			out.RTTMs = -1
		}
		if info.Delivery_rate > 0 {
			bps := info.Delivery_rate * 8
			if bps > uint64(math.MaxInt64) {
				out.DeliveryRateBps = math.MaxInt64
			} else {
				out.DeliveryRateBps = int64(bps)
			}
		}
		out.BusyTimeUs = info.Busy_time
		out.RwndLimitedUs = info.Rwnd_limited
		ok = true
	}); err != nil || ctrlErr != nil || !ok {
		return tcpStreamMetrics{}, false
	}
	return out, true
}

// readTCPConnStats reads total TCP retransmissions and smoothed RTT (ms) from a Linux TCP socket via TCP_INFO.
func readTCPConnStats(conn net.Conn) (retrans int, rttMs int, ok bool) {
	m, valid := readTCPStreamMetrics(conn)
	if !valid {
		return -1, -1, false
	}
	if m.TotalRetrans > math.MaxInt32 {
		retrans = math.MaxInt32
	} else {
		retrans = int(m.TotalRetrans)
	}
	if m.RTTMs < 0 {
		rttMs = 0
	} else {
		rttMs = m.RTTMs
	}
	return retrans, rttMs, true
}
