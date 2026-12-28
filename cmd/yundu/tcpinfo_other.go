//go:build !linux

package main

import "net"

type tcpStreamMetrics struct {
	TotalRetrans    uint64
	DataSegsOut     uint64
	RTTMs           int
	DeliveryRateBps int64
	BusyTimeUs      uint64
	RwndLimitedUs   uint64
}

// readTCPStreamMetrics returns unavailable stats on non-Linux hosts where Linux TCP_INFO is not present.
func readTCPStreamMetrics(net.Conn) (tcpStreamMetrics, bool) {
	return tcpStreamMetrics{}, false
}

// readTCPConnStats returns unavailable stats on non-Linux hosts where Linux TCP_INFO is not present.
func readTCPConnStats(net.Conn) (retrans int, rttMs int, ok bool) {
	return -1, -1, false
}
