package main

import (
	"context"
	"sync"
	"time"
)

type requestTrafficMeterContextKey struct{}

func requestTrafficMeterFromContext(ctx context.Context) *requestTrafficMeter {
	if ctx == nil {
		return nil
	}
	meter, _ := ctx.Value(requestTrafficMeterContextKey{}).(*requestTrafficMeter)
	return meter
}

type requestTrafficMeter struct {
	inst          *ProxyInstance
	mu            sync.Mutex
	startedMinute int64
	localIn       int64
	localOut      int64
	streaming     bool
	finished      bool
	share         *shareUserState
}

// billableBytes applies the panel's traffic billing mode, so share-user usage
// is counted the same way as site quotas.
func (inst *ProxyInstance) billableBytes(bytesIn, bytesOut int64) int64 {
	if inst != nil && inst.quota != nil && inst.quota.pm != nil && inst.quota.pm.database != nil &&
		inst.quota.pm.database.currentSystemSettings().TrafficBillingMode == "outbound" {
		return bytesOut
	}
	return bytesIn + bytesOut
}

// setShareUser attributes this request's bytes to a share user as well.
func (m *requestTrafficMeter) setShareUser(user *shareUserState) {
	if m == nil || user == nil {
		return
	}
	m.mu.Lock()
	m.share = user
	m.mu.Unlock()
}

func newRequestTrafficMeter(inst *ProxyInstance) *requestTrafficMeter {
	return newRequestTrafficMeterAt(inst, time.Now())
}

func newRequestTrafficMeterAt(inst *ProxyInstance, at time.Time) *requestTrafficMeter {
	if inst == nil {
		return nil
	}
	inst.trafficMu.Lock()
	inst.activeTrafficMeters.Add(1)
	inst.trafficMu.Unlock()
	return &requestTrafficMeter{inst: inst, startedMinute: trafficMinuteStart(at)}
}

func (inst *ProxyInstance) addMinuteTraffic(minuteStart, bytesIn, bytesOut, requests int64, addGlobal bool) {
	if inst == nil || bytesIn == 0 && bytesOut == 0 && requests == 0 {
		return
	}
	inst.trafficMu.Lock()
	defer inst.trafficMu.Unlock()
	if addGlobal {
		inst.bytesIn.Add(bytesIn)
		inst.bytesOut.Add(bytesOut)
	}
	if inst.pendingMinuteTraffic == nil {
		inst.pendingMinuteTraffic = make(map[int64]trafficMinuteDelta)
	}
	delta := inst.pendingMinuteTraffic[minuteStart]
	delta.BytesIn += bytesIn
	delta.BytesOut += bytesOut
	delta.Requests += requests
	inst.pendingMinuteTraffic[minuteStart] = delta
	inst.flushBytesIn += bytesIn
	inst.flushBytesOut += bytesOut
}

func (m *requestTrafficMeter) promoteLocked() {
	if m == nil || m.streaming {
		return
	}
	m.streaming = true
	if m.localIn != 0 || m.localOut != 0 {
		m.inst.addMinuteTraffic(m.startedMinute, m.localIn, m.localOut, 0, false)
		m.localIn, m.localOut = 0, 0
	}
}

func (m *requestTrafficMeter) promote() {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.promoteLocked()
}

func (m *requestTrafficMeter) add(bytesIn, bytesOut int64, at time.Time) {
	if m == nil || bytesIn == 0 && bytesOut == 0 {
		return
	}
	minute := trafficMinuteStart(at)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.finished {
		return
	}
	billed := m.inst.billableBytes(bytesIn, bytesOut)
	if m.share != nil {
		m.share.pending.Add(billed)
	}
	if m.inst != nil && m.inst.quota != nil && m.inst.quota.pm != nil && m.inst.quota.pm.edges != nil {
		m.inst.quota.pm.edges.recordMasterTraffic(billed, bytesOut)
		if m.share != nil && bytesOut > 0 && m.inst.quota.pm.edges.adaptive != nil {
			m.inst.quota.pm.edges.adaptive.recordUserNodeTraffic(m.share.id, 0, bytesOut)
		}
	}
	if !m.streaming && minute == m.startedMinute {
		m.inst.bytesIn.Add(bytesIn)
		m.inst.bytesOut.Add(bytesOut)
		m.localIn += bytesIn
		m.localOut += bytesOut
		return
	}
	if !m.streaming {
		m.promoteLocked()
	}
	m.inst.addMinuteTraffic(minute, bytesIn, bytesOut, 0, true)
}

func (m *requestTrafficMeter) addIn(n int64)  { m.add(n, 0, time.Now()) }
func (m *requestTrafficMeter) addOut(n int64) { m.add(0, n, time.Now()) }

func (m *requestTrafficMeter) finish(at time.Time) {
	if m == nil {
		return
	}
	m.mu.Lock()
	if m.finished {
		m.mu.Unlock()
		return
	}
	m.finished = true
	minute := trafficMinuteStart(at)
	if m.streaming {
		m.inst.addMinuteTraffic(minute, 0, 0, 1, false)
	} else {
		m.inst.addMinuteTraffic(minute, m.localIn, m.localOut, 1, false)
		m.localIn, m.localOut = 0, 0
	}
	m.inst.reqCount.Add(1)
	m.inst.pendingRequests.Add(1)
	m.mu.Unlock()
	m.inst.activeTrafficMeters.Add(-1)
}
