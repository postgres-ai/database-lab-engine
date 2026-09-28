/*
2019 © Postgres.ai
*/

// Package util provides shared Joe utilities.
package util

import (
	"fmt"
	"math"
	"time"
)

const (
	// NA defines the "not available" placeholder.
	NA = "N/A"
)

func EqualStringSlicesUnordered(x, y []string) bool {
	xMap := make(map[string]int)
	yMap := make(map[string]int)

	for _, xElem := range x {
		xMap[xElem]++
	}

	for _, yElem := range y {
		yMap[yElem]++
	}

	for xMapKey, xMapVal := range xMap {
		if yMap[xMapKey] != xMapVal {
			return false
		}
	}

	for yMapKey, yMapVal := range yMap {
		if xMap[yMapKey] != yMapVal {
			return false
		}
	}

	return true
}

func Contains(list []string, s string) bool {
	for _, item := range list {
		if s == item {
			return true
		}
	}

	return false
}

func SecondsAgo(ts time.Time) uint {
	now := time.Now()
	return uint(math.Floor(now.Sub(ts).Seconds()))
}

func MinutesAgo(ts time.Time) uint {
	now := time.Now()
	return uint(math.Floor(now.Sub(ts).Minutes()))
}

func RunInterval(d time.Duration, fn func()) chan struct{} {
	ticker := time.NewTicker(d)
	quit := make(chan struct{})

	go func() {
		for {
			select {
			case <-ticker.C:
				fn()
			case <-quit:
				ticker.Stop()
				return
			}
		}
	}()

	// Use `close(quit)` to stop interval execution.
	return quit
}

func DurationToString(value time.Duration) string {
	return MillisecondsToString(float64(value / time.Millisecond))
}

func MillisecondsToString(value float64) string {
	const (
		millisecondsPerSecond = float64(time.Second / time.Millisecond)
		millisecondsPerMinute = float64(time.Minute / time.Millisecond)
	)

	switch {
	case value < millisecondsPerSecond:
		return fmt.Sprintf("%.3f ms", value)
	case value < millisecondsPerMinute:
		return fmt.Sprintf("%.3f s", value/millisecondsPerSecond)
	default:
		return fmt.Sprintf("%.3f min", value/millisecondsPerMinute)
	}
}
