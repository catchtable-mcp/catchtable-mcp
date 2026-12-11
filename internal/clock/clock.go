package clock

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"

	"catchtable-sniper-mcp/internal/transport"
)

// Result holds the calibrated server clock offset and median network RTT.
type Result struct {
	Offset       time.Duration `json:"offset_ns"`
	OffsetMS     float64       `json:"clock_offset_ms"`
	MedianRTT    time.Duration `json:"median_rtt_ns"`
	MedianRTTMS  float64       `json:"median_rtt_ms"`
	Samples      int           `json:"samples"`
	CalibratedAt time.Time     `json:"calibrated_at"`
}

// NowServer returns the estimated current server time using the calibrated offset.
func (r Result) NowServer() time.Time {
	return time.Now().Add(r.Offset)
}

// LocalFireAt computes the monotonic local firing timestamp for a target server time.
// It uses time.Now().Add(...) to preserve Go's monotonic clock reading.
func (r Result) LocalFireAt(targetServerTime time.Time, leadTime time.Duration) time.Time {
	return time.Now().Add(targetServerTime.Sub(r.NowServer()) - (r.MedianRTT / 2) - leadTime)
}

// Calibrate measures RTT and server clock offset by probing probeURL multiple times and taking medians.
func Calibrate(
	ctx context.Context,
	client *transport.Client,
	method string,
	probeURL string,
	headers map[string]string,
	headerOrder []string,
	timeJSONField string,
	samples int,
	interval time.Duration,
) (Result, error) {
	if samples <= 0 {
		samples = 5
	}
	if method == "" {
		method = fhttp.MethodHead
	}

	offsets := make([]time.Duration, 0, samples)
	rtts := make([]time.Duration, 0, samples)

	for i := range samples {
		if i > 0 && interval > 0 {
			timer := time.NewTimer(interval)
			select {
			case <-ctx.Done():
				timer.Stop()
				return Result{}, ctx.Err()
			case <-timer.C:
			}
		}

		t0 := time.Now()
		resp, err := client.Do(ctx, method, probeURL, headers, headerOrder, nil)
		t1 := time.Now()
		if err != nil {
			continue
		}

		rtt := t1.Sub(t0)
		serverTime, ok := parseServerTime(resp, timeJSONField)
		if !ok {
			continue
		}
		midpoint := t0.Add(rtt / 2)
		offsets = append(offsets, serverTime.Sub(midpoint))
		rtts = append(rtts, rtt)
	}

	if len(offsets) == 0 {
		return Result{}, fmt.Errorf("clock calibration failed: no valid server time samples from %s", probeURL)
	}

	medOffset := medianDuration(offsets)
	medRTT := medianDuration(rtts)
	return Result{
		Offset:       medOffset,
		OffsetMS:     float64(medOffset.Microseconds()) / 1000.0,
		MedianRTT:    medRTT,
		MedianRTTMS:  float64(medRTT.Microseconds()) / 1000.0,
		Samples:      len(offsets),
		CalibratedAt: time.Now(),
	}, nil
}

func parseServerTime(resp *transport.Response, timeJSONField string) (time.Time, bool) {
	if timeJSONField != "" && len(resp.Body) > 0 {
		var payload map[string]any
		if err := json.Unmarshal(resp.Body, &payload); err == nil {
			if raw, exists := lookupJSONField(payload, timeJSONField); exists {
				if t, ok := parseTimestampValue(raw); ok {
					return t, true
				}
			}
		}
	}

	if msHeader := resp.Headers.Get("X-Server-Time-Ms"); msHeader != "" {
		if ms, err := strconv.ParseInt(strings.TrimSpace(msHeader), 10, 64); err == nil {
			return time.UnixMilli(ms), true
		}
	}

	if dateHeader := resp.Headers.Get("Date"); dateHeader != "" {
		if t, err := fhttp.ParseTime(dateHeader); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

func lookupJSONField(m map[string]any, dottedPath string) (any, bool) {
	parts := strings.Split(dottedPath, ".")
	var cur any = m
	for _, p := range parts {
		obj, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		val, exists := obj[p]
		if !exists {
			return nil, false
		}
		cur = val
	}
	return cur, true
}

func parseTimestampValue(v any) (time.Time, bool) {
	switch val := v.(type) {
	case float64:
		if val > 1e12 {
			return time.UnixMilli(int64(val)), true
		}
		return time.Unix(int64(val), 0), true
	case string:
		if ms, err := strconv.ParseInt(strings.TrimSpace(val), 10, 64); err == nil {
			if ms > 1e12 {
				return time.UnixMilli(ms), true
			}
			return time.Unix(ms, 0), true
		}
		if t, err := time.Parse(time.RFC3339Nano, val); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

func medianDuration(vals []time.Duration) time.Duration {
	sorted := slices.Clone(vals)
	slices.Sort(sorted)
	n := len(sorted)
	if n%2 == 1 {
		return sorted[n/2]
	}
	return (sorted[n/2-1] + sorted[n/2]) / 2
}
