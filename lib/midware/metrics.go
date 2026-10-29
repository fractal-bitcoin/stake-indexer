package midware

import (
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	kAll        int = iota // total bucket index
	kThisSecond     = iota // current-second bucket index
	kLastSecond     = iota // previous-second bucket index
	kThisMinute     = iota // current-minute bucket index
	kLastMinute     = iota // previous-minute bucket index
	kNum            = iota

	mapNumMax int64 = 100000
)

var programStartTime = time.Now()

var enabledMetricsDuration []int = []int{
	// kAll,
	kThisSecond, kThisMinute,
}

var enabledMetricsDurationWithAll []int = []int{
	kAll,
	kThisSecond, kThisMinute,
}

var enabledMetricsDurationDump []int = []int{
	kAll,
	kThisSecond, kThisMinute,
	kLastSecond, kLastMinute,
}

var modifiedDuration [kNum]time.Duration = [kNum]time.Duration{
	kAll:        time.Hour * 876000, // 100 years, int64 is 292 years
	kThisSecond: time.Second,
	kLastSecond: time.Second * 2,
	kThisMinute: time.Minute,
	kLastMinute: time.Minute * 2,
}

var metricsKeyName [kNum]string = [kNum]string{
	kAll:        "total",
	kThisSecond: "second",
	kLastSecond: "second",
	kThisMinute: "minute",
	kLastMinute: "minute",
}

var metricsStageName [kNum]string = [kNum]string{
	kAll:        "past",
	kThisSecond: "now",
	kLastSecond: "past",
	kThisMinute: "now",
	kLastMinute: "past",
}

type metricsItem struct {
	v [kNum]metricsValue
	m sync.RWMutex
}

type metricsValue struct {
	expiredTime time.Time
	value       int64 // value
	latency     int64 // latency
}

type serviceKey struct {
	Name string
	Type string
}

type serviceMetrics struct {
	metricsItemIdx   map[serviceKey]int64
	metricsKeyCache  [mapNumMax]serviceKey
	metricsItemCache [mapNumMax]metricsItem
	m                sync.RWMutex
	n                *int64
}

var ServiceMetrics *serviceMetrics = &serviceMetrics{
	metricsItemIdx: make(map[serviceKey]int64),
	n:              new(int64),
}

func metricFormat(strBuilder *strings.Builder, key, sName, sType, stage string, value int64) {
	fmt.Fprintf(strBuilder, `%s{name="%s",type="%s",stage="%s"} %d%s`, key, sName, sType, stage, value, "\n")
}

func (sm *serviceMetrics) Dump(keyFilter, typeFilter, stageFilter string) (metrics string) {
	metricsCount := atomic.LoadInt64(sm.n)

	var metricsBuilder strings.Builder

	metricFormat(&metricsBuilder, "metrics_num", "debug", "runtime", "now", metricsCount)

	// goroutine number
	metricFormat(&metricsBuilder, "goroutine_num", "debug", "runtime", "now", int64(runtime.NumGoroutine()))
	metricFormat(&metricsBuilder, "uptime", "debug", "runtime", "now", int64(time.Since(programStartTime)/time.Second))

	// memory
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	metricFormat(&metricsBuilder, "memory_alloc", "debug", "runtime", "now", int64(ms.Alloc))
	metricFormat(&metricsBuilder, "memory_heap_idle", "debug", "runtime", "now", int64(ms.HeapIdle))
	metricFormat(&metricsBuilder, "memory_heap_released", "debug", "runtime", "now", int64(ms.HeapReleased))

	for idx := range make([]struct{}, metricsCount) {
		itemIdx := int64(idx)
		sName := sm.metricsKeyCache[itemIdx].Name
		sType := sm.metricsKeyCache[itemIdx].Type
		if typeFilter != "-" && typeFilter != sType { // match type
			continue
		}

		sm.flushData(itemIdx)
		data := &(sm.metricsItemCache[itemIdx])
		// Dump also clears expired counters, so it requires exclusive access.
		data.m.Lock()

		for _, durIdx := range enabledMetricsDurationDump {
			stage := metricsStageName[durIdx]
			if stageFilter != "-" && stageFilter != stage { // match stage
				continue
			}

			if data.v[durIdx].value == 0 {
				continue
			}

			keyName := metricsKeyName[durIdx]

			// output counter metrics
			if data.v[durIdx].latency == 0 {
				if time.Now().After(data.v[durIdx].expiredTime) {
					data.v[durIdx].value = 0 // cleanup expired counter data
					break
				}
				metricFormat(&metricsBuilder, "counter_"+keyName, sName, sType, stage, data.v[durIdx].value)
				break
			}

			if keyFilter != "-" && keyFilter != keyName { // match key
				continue
			}
			metricFormat(&metricsBuilder, "queries_"+keyName, sName, sType, stage, data.v[durIdx].value)
			// metricFormat(&metricsBuilder, "latency_"+keyName, sName, sType, stage, data.v[durIdx].latency)
			metricFormat(&metricsBuilder, "latency_avg_"+keyName, sName, sType, stage, data.v[durIdx].latency/data.v[durIdx].value)
		}

		data.m.Unlock()
	}

	metrics = metricsBuilder.String()
	return metrics
}

// flushData rotates time-windowed metric buckets.
func (sm *serviceMetrics) flushData(itemIdx int64) {
	data := &(sm.metricsItemCache[itemIdx])
	data.m.Lock()
	defer data.m.Unlock()

	// Total
	if data.v[kAll].latency > int64(modifiedDuration[kAll]) {
		data.v[kAll].value = 0
		data.v[kAll].latency = 0
	}
	now := time.Now()
	for _, durIdx := range enabledMetricsDuration {
		if data.v[durIdx+1].value == 0 && data.v[durIdx].value == 0 {
			continue
		}

		if now.After(data.v[durIdx].expiredTime) {
			data.v[durIdx+1].value = data.v[durIdx].value
			data.v[durIdx+1].latency = data.v[durIdx].latency
			data.v[durIdx].expiredTime = now.Add(modifiedDuration[durIdx])
			data.v[durIdx].value = 0
			data.v[durIdx].latency = 0
		}
	}
}

func (sm *serviceMetrics) addOrSet(serviceName, serviceType string, isAdd bool, value int64, expire time.Duration) {
	serviceKeyPair := serviceKey{
		Name: serviceName,
		Type: serviceType,
	}

	sm.m.RLock()
	itemIdx, ok := sm.metricsItemIdx[serviceKeyPair]
	sm.m.RUnlock()
	if !ok {
		// add a new metrics item
		nextItemIdx := atomic.LoadInt64(sm.n)
		for {
			if atomic.CompareAndSwapInt64(sm.n, nextItemIdx, (nextItemIdx + 1)) {
				break
			}
			nextItemIdx = atomic.LoadInt64(sm.n)
		}
		// cap maximum metric entries
		if nextItemIdx >= mapNumMax {
			return
		}
		itemIdx = nextItemIdx
		sm.metricsKeyCache[itemIdx].Name = serviceName
		sm.metricsKeyCache[itemIdx].Type = serviceType

		sm.m.Lock()
		sm.metricsItemIdx[serviceKeyPair] = itemIdx
		sm.m.Unlock()
	}

	data := &(sm.metricsItemCache[itemIdx])
	data.m.Lock()
	defer data.m.Unlock()

	data.v[kAll].expiredTime = time.Now().Add(expire)
	if isAdd {
		data.v[kAll].value += value
	} else {
		data.v[kAll].value = value
	}
}

// Set sets a counter value with an expiration duration.
func (sm *serviceMetrics) Set(serviceName, serviceType string, value int64, expire time.Duration) {
	sm.addOrSet(serviceName, serviceType, false, value, expire)
}

// Inc increments a counter without custom expiration.
func (sm *serviceMetrics) Inc(serviceName, serviceType string) {
	sm.addOrSet(serviceName, serviceType, true, 1, modifiedDuration[kAll])
}

// Dec decrements a counter without custom expiration.
func (sm *serviceMetrics) Dec(serviceName, serviceType string) {
	sm.addOrSet(serviceName, serviceType, true, -1, modifiedDuration[kAll])
}

// Observe records a request and its latency.
func (sm *serviceMetrics) Observe(serviceName, serviceType string, latencyDuration time.Duration) {
	serviceName = strings.ReplaceAll(serviceName, `"`, "")
	sm.Update(serviceName, serviceType, latencyDuration)
}

func (sm *serviceMetrics) Update(serviceName, serviceType string, latencyDuration time.Duration) {
	latency := int64(latencyDuration)
	if latency <= 0 {
		latency = 1
	}
	serviceKeyPair := serviceKey{
		Name: serviceName,
		Type: serviceType,
	}

	sm.m.RLock()
	itemIdx, ok := sm.metricsItemIdx[serviceKeyPair]
	sm.m.RUnlock()
	if !ok {
		// add a new metrics item
		nextItemIdx := atomic.LoadInt64(sm.n)
		for {
			if atomic.CompareAndSwapInt64(sm.n, nextItemIdx, (nextItemIdx + 1)) {
				break
			}
			nextItemIdx = atomic.LoadInt64(sm.n)
		}
		// cap maximum metric entries
		if nextItemIdx >= mapNumMax {
			return
		}
		itemIdx = nextItemIdx
		// initialize metric window timestamps
		for _, durIdx := range enabledMetricsDuration {
			sm.metricsItemCache[itemIdx].v[durIdx].expiredTime = time.Now().Add(modifiedDuration[durIdx])
		}
		sm.metricsKeyCache[itemIdx].Name = serviceName
		sm.metricsKeyCache[itemIdx].Type = serviceType

		sm.m.Lock()
		sm.metricsItemIdx[serviceKeyPair] = itemIdx
		sm.m.Unlock()
	} else {
		// rotate buckets before writing new values
		sm.flushData(itemIdx)
	}

	data := &(sm.metricsItemCache[itemIdx])
	data.m.Lock()
	defer data.m.Unlock()

	for _, durIdx := range enabledMetricsDurationWithAll {
		// QPS
		data.v[durIdx].value += 1
		// Response Time
		data.v[durIdx].latency += latency
	}
}
