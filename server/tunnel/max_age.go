package tunnel

import (
	"context"
	"math"
	"math/rand/v2"
	"time"

	pb "github.com/cortexapps/axon-server/.generated/proto/tunnelpb"
	"go.uber.org/zap"
)

// Ending streams at STREAM_MAX_AGE.
//
// The load balancer places each new stream and never moves one, so after a
// restart every agent sits on the servers that stayed up, and calls follow
// them there. The agent recycles its own streams too, but only every 3-5h,
// and only agents built with that change. Ending idle streams here, on a
// cadence set per environment, lets the balancer re-place them for every
// agent in the field.
const (
	// maxAgeSweep is how often the server looks for streams past their age.
	maxAgeSweep = 10 * time.Second
	// maxAgeQuiet is how long a stream must have been idle to be ended, so
	// one between two calls of a burst is left alone.
	maxAgeQuiet = 30 * time.Second
	// maxAgeJitter spreads each stream's age by ±10%, so the streams an
	// agent opened together after a restart do not come due together.
	maxAgeJitter = 0.1
	// streamEndSendTimeout bounds how long StreamEnd may take to send before
	// the stream is closed without it.
	streamEndSendTimeout = 5 * time.Second
)

// streamEndAt is when a stream opened at openedAt reaches maxAge, jittered
// for this stream.
func streamEndAt(openedAt time.Time, maxAge time.Duration) int64 {
	f := 1 + maxAgeJitter*(2*rand.Float64()-1)
	return openedAt.Add(time.Duration(float64(maxAge) * f)).UnixNano()
}

// maxAgeLimit is how many streams one sweep may end: the server's streams
// spread evenly over maxAge, so it turns them all over about once per
// maxAge without a burst of reconnects. At least one, so a server with few
// streams still makes progress.
func maxAgeLimit(streams int, maxAge time.Duration) int {
	if streams <= 0 || maxAge <= 0 {
		return 0
	}
	n := int(math.Ceil(float64(streams) * float64(maxAgeSweep) / float64(maxAge)))
	return max(n, 1)
}

// RunStreamMaxAge ends idle streams past StreamMaxAge until ctx is done. It
// does nothing when StreamMaxAge is 0.
func (s *Service) RunStreamMaxAge(ctx context.Context) {
	maxAge := s.config.StreamMaxAge
	if maxAge <= 0 {
		return
	}
	ticker := time.NewTicker(maxAgeSweep)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.endAgedStreams(time.Now(), maxAge)
		}
	}
}

// endAgedStreams runs one sweep: it claims the streams due, then tells each
// agent and closes the stream. The close is logged by the stream's own
// handler, with reason max_age.
func (s *Service) endAgedStreams(now time.Time, maxAge time.Duration) int {
	claimed := s.registry.ClaimAged(now, maxAgeQuiet, maxAgeLimit(s.registry.StreamCount(), maxAge))
	// Each on its own, so one stream slow to take StreamEnd cannot hold up
	// the rest or the next sweep.
	for _, h := range claimed {
		go h.End(pb.StreamEnd_MAX_AGE)
	}
	if n := len(claimed); n > 0 {
		s.metrics.StreamsEnded.Inc(int64(n))
		s.logger.Debug("Ended streams past their maximum age", zap.Int("count", n))
	}
	return len(claimed)
}
