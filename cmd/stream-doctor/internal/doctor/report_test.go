package doctor

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	audiostream "github.com/tphakala/go-audio-stream"
	"github.com/tphakala/go-audio-stream/rtsp"
)

// goldenReport builds the Report matching the golden markdown fixture
// (testdata/report_golden.md) byte for byte.
func goldenReport() Report {
	return Report{
		RedactedURL: "rtsp://[redacted]/Preview_01_main",
		Result:      "capture OK",
		Steps: []HandshakeStep{
			{Name: stepDial, OK: true, Elapsed: 12 * time.Millisecond},
			{Name: stepDescribe, OK: true, Elapsed: 8 * time.Millisecond},
			{Name: stepSetup, OK: true, Elapsed: 6 * time.Millisecond},
			{Name: stepPlay, OK: true, Elapsed: 7 * time.Millisecond},
		},
		Session: rtsp.SessionInfo{
			Server:          "TestCam/1.0",
			AuthScheme:      testDigestAuth,
			SessionTimeout:  60 * time.Second,
			KeepaliveMethod: testGetParameter,
			Channels:        []rtsp.ChannelPair{{TrackID: 0, RTP: 0, RTCP: 1}},
		},
		Tracks: []rtsp.Track{
			{ID: 0, Media: audiostream.MediaAudio, Codec: audiostream.CodecAAC{AudioSpecificConfig: []byte{0x14, 0x08}}, ClockRate: 16000, Channels: 1, PayloadType: 97, FMTP: testAACFmtp},
			{ID: 1, Media: audiostream.MediaVideo, Codec: audiostream.CodecUnknown{RTPMap: testH264}, ClockRate: 90000, Channels: 0, PayloadType: 96},
		},
		AudioTrack: rtsp.Track{ID: 0, Media: audiostream.MediaAudio, Codec: audiostream.CodecAAC{AudioSpecificConfig: []byte{0x14, 0x08}}, ClockRate: 16000, Channels: 1, PayloadType: 97, FMTP: testAACFmtp},
		HaveAudio:  true,
		Capture: CaptureStats{
			Packets: 500, Bytes: 64000, WireBytes: 70000, Lost: 0, LossRatio: 0,
			Duplicates: 0, Malformed: 2, SSRCResets: 1, MaxGap: 0,
			Bitrate: 51200, WireBitrate: 56000, JitterMS: 0.586,
			HaveLastFrame: true, LastFrameAge: 400 * time.Millisecond,
			SenderClock:  audiostream.SenderClock{Valid: true},
			SenderWall:   time.Date(2026, 8, 4, 9, 12, 33, 512_000_000, time.UTC),
			SenderOffset: 120 * time.Millisecond,
		},
		CaptureShown: true,
		Window:       10 * time.Second,
		Reason:       EndCompleted,
		Listen: ListenResult{
			Written: true, SampleRate: 16000, Channels: 1, Frames: 160000,
			SenderStart: time.Date(2026, 8, 4, 9, 12, 23, 512_000_000, time.UTC),
		},
	}
}

func TestRenderReportGolden(t *testing.T) {
	t.Parallel()
	want, err := os.ReadFile("testdata/report_golden.md")
	if err != nil {
		t.Fatalf("reading golden fixture: %v", err)
	}
	got := renderReport(goldenReport(), testEnv())
	if got != string(want) {
		t.Errorf("renderReport mismatch:\n--- got ---\n%s\n--- want ---\n%s", got, string(want))
	}
}

// source-filtered and media-gap are surfaced by both the walkthrough and the
// markdown report when nonzero, and omitted entirely when zero so the common case
// (and every source that cannot measure them) carries no permanently-zero line.
func TestCaptureNonzeroOnlyLines(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		capture CaptureStats
		label   string // in the walkthrough
		key     string // in the report
		value   string
	}{
		{"source filtered", CaptureStats{SourceFiltered: 3}, "src-filtered", "source-filtered", "3"},
		{"media gap", CaptureStats{MediaGaps: 2, MediaGapTotal: 3020 * time.Millisecond, MediaGapMax: 3 * time.Second},
			"media gap", "media-gap", "3.020s (count 2, largest 3.000s)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var rc, rp strings.Builder
			shown := &Report{CaptureShown: true, Reason: EndCompleted, Capture: tc.capture}
			renderCapture(&rc, shown)
			if row := fmt.Sprintf(captureStr, tc.label, tc.value); !strings.Contains(rc.String(), row) {
				t.Errorf("walkthrough omits %q:\n%s", row, rc.String())
			}
			reportCapture(&rp, shown)
			if line := fmt.Sprintf("  %s: %s\n", tc.key, tc.value); !strings.Contains(rp.String(), line) {
				t.Errorf("report omits %q:\n%s", line, rp.String())
			}

			rc.Reset()
			rp.Reset()
			zero := &Report{CaptureShown: true, Reason: EndCompleted}
			renderCapture(&rc, zero)
			if strings.Contains(rc.String(), tc.label) {
				t.Errorf("walkthrough shows %s when zero:\n%s", tc.label, rc.String())
			}
			reportCapture(&rp, zero)
			if strings.Contains(rp.String(), tc.key) {
				t.Errorf("report shows %s when zero:\n%s", tc.key, rp.String())
			}
		})
	}
}

func TestRenderReportRedaction(t *testing.T) {
	t.Parallel()
	r := goldenReport()
	r.RedactedURL = redactTarget("rtsp://admin:hunter2@cam:554/s")
	r.Listen = ListenResult{Written: true, SampleRate: 16000, Channels: 1, Frames: 160000}

	got := renderReport(r, testEnv())
	if !strings.Contains(got, redactedToken) {
		t.Errorf("report does not contain the redaction token %q", redactedToken)
	}
	if strings.Contains(got, "hunter2") {
		t.Error("report leaks the password")
	}
	if strings.Contains(got, "admin") {
		t.Error("report leaks the username")
	}
	if strings.Contains(got, "cam") {
		t.Error("report leaks the host")
	}
	// ListenResult carries no path field, so a written WAV can never surface
	// a local file path in the report; this asserts the intended shape of
	// the Listen line rather than a specific path string.
	if strings.Contains(got, "--wav") || strings.Contains(got, ".wav") {
		t.Error("report mentions the --wav output path")
	}
}

func TestRenderReportUnsupported(t *testing.T) {
	t.Parallel()
	r := Report{
		RedactedURL: redactedStreamURL,
		Result:      "unsupported audio codec",
		Steps: []HandshakeStep{
			{Name: stepDial, OK: true, Elapsed: 5 * time.Millisecond},
			{Name: stepDescribe, OK: true, Elapsed: 5 * time.Millisecond},
			{Name: stepSetup, OK: true, Elapsed: 5 * time.Millisecond},
			{Name: stepPlay, OK: true, Elapsed: 5 * time.Millisecond},
		},
		Session: rtsp.SessionInfo{AuthScheme: rtsp.AuthNone, KeepaliveMethod: "OPTIONS"},
		Tracks: []rtsp.Track{
			{ID: 0, Media: audiostream.MediaAudio, Codec: audiostream.CodecUnknown{RTPMap: testUnknownRTPMap}, ClockRate: 8000, Channels: 1},
		},
		AudioTrack: rtsp.Track{ID: 0, Media: audiostream.MediaAudio, Codec: audiostream.CodecUnknown{RTPMap: testUnknownRTPMap}, ClockRate: 8000, Channels: 1},
		HaveAudio:  true,
		Listen:     ListenResult{Skipped: true, SkipReason: "codec not supported for the listen check"},
	}

	got := renderReport(r, testEnv())
	if !strings.Contains(got, "result: unsupported audio codec") {
		t.Errorf("report does not contain the unsupported-codec result line:\n%s", got)
	}
	if !strings.Contains(got, r.Listen.SkipReason) {
		t.Errorf("report does not contain the skip reason:\n%s", got)
	}
}

func TestRenderReportSessionDetailsPreSetup(t *testing.T) {
	t.Parallel()
	// A run that fails before SETUP has negotiated no session timeout and
	// no interleaved channels; the report must show only the DIAL-scoped
	// lines (auth, keepalive), never a misleading "Session timeout: 0s" or
	// "channels n/a".
	r := Report{
		RedactedURL: redactedStreamURL,
		Result:      authFailedPhrase,
		Steps: []HandshakeStep{
			{Name: stepDial, OK: true, Elapsed: 5 * time.Millisecond},
			{Name: stepDescribe, Elapsed: 5 * time.Millisecond, Detail: "auth failed"},
		},
		Session: rtsp.SessionInfo{AuthScheme: testDigestAuth, KeepaliveMethod: testGetParameter},
	}

	got := renderReport(r, testEnv())
	if !strings.Contains(got, "  auth: ") || !strings.Contains(got, "  keepalive: "+testGetParameter) {
		t.Errorf("report is missing the DIAL-scoped session lines:\n%s", got)
	}
	if strings.Contains(got, "session-timeout") || strings.Contains(got, "transport") {
		t.Errorf("report shows SETUP-scoped session lines before SETUP succeeded:\n%s", got)
	}
}

// TestRenderReportCaptureNoneForms covers the report's telemetry degradation:
// a capture with no wire bytes, no frame seen, and no RTCP sender report omits
// the wire lines and renders the "none" forms for the last-frame and
// sender-clock lines.
func TestRenderReportCaptureNoneForms(t *testing.T) {
	t.Parallel()
	r := Report{
		RedactedURL:  redactedStreamURL,
		Steps:        []HandshakeStep{{Name: stepDial, OK: true, Elapsed: 5 * time.Millisecond}},
		Session:      rtsp.SessionInfo{AuthScheme: rtsp.AuthNone, KeepaliveMethod: testGetParameter},
		AudioTrack:   rtsp.Track{ID: 0, Media: audiostream.MediaAudio, Codec: audiostream.CodecOpus{}},
		HaveAudio:    true,
		Capture:      CaptureStats{Packets: 10, Bytes: 320},
		CaptureShown: true,
		Window:       10 * time.Second,
		Reason:       EndCompleted,
	}
	got := renderReport(r, testEnv())
	if strings.Contains(got, "wire-bytes:") || strings.Contains(got, "wire-bitrate:") {
		t.Errorf("wire lines must be omitted when WireBytes is zero:\n%s", got)
	}
	if !strings.Contains(got, "  last-frame: none\n") {
		t.Errorf("report missing the last-frame none form:\n%s", got)
	}
	if !strings.Contains(got, "  sender-clock: none (no usable RTCP sender report)\n") {
		t.Errorf("report missing the sender-clock none form:\n%s", got)
	}
}

// TestRenderReportSenderClockRateless pins the full computeStats-to-report
// flow for a valid RTCP sender report on a track that declared no clock rate
// with no captured frames: the mapping is unusable (WallClock cannot
// extrapolate without a rate), so the report must show the no-clock-rate none
// form, never a timestamp for a mapping that does not exist.
func TestRenderReportSenderClockRateless(t *testing.T) {
	t.Parallel()
	ntp := time.Date(2026, 8, 4, 9, 12, 33, 0, time.UTC)
	lib := audiostream.TrackStats{SenderClock: audiostream.SenderClock{NTPTime: ntp, ReceivedAt: ntp, ClockRate: 0, Valid: true}}
	c := computeStats(nil, &lib, 0, time.Second, time.Time{})
	if !c.SenderWall.IsZero() || c.SenderOffset != 0 {
		t.Fatalf("computeStats derived a mapping for a rate-less report: SenderWall = %v, SenderOffset = %v", c.SenderWall, c.SenderOffset)
	}

	r := Report{
		RedactedURL:  redactedStreamURL,
		AudioTrack:   rtsp.Track{ID: 0, Media: audiostream.MediaAudio, Codec: audiostream.CodecOpus{}},
		HaveAudio:    true,
		Capture:      c,
		CaptureShown: true,
		Window:       10 * time.Second,
		Reason:       EndCompleted,
	}
	got := renderReport(r, testEnv())
	if !strings.Contains(got, "  sender-clock: none (sender report, no clock rate)\n") {
		t.Errorf("report missing the rate-less sender-clock none form:\n%s", got)
	}
	if strings.Contains(got, "sender-clock: 20") || strings.Contains(got, "0001-01-01") {
		t.Errorf("report rendered a timestamp for an unusable sender clock:\n%s", got)
	}
}

func TestRenderReportEndReasons(t *testing.T) {
	t.Parallel()
	cases := []struct {
		reason EndReason
		phrase string
	}{
		{EndCompleted, endReasonCompletedLabel},
		{EndWatchdog, "silence (read timeout)"},
		{EndTeardown, "server teardown"},
		{EndDisconnect, endReasonDisconnectLabel},
		{EndCancelled, endReasonCancelledLabel},
		{EndTruncated, "truncated (capture cap)"},
	}
	for _, tc := range cases {
		t.Run(tc.phrase, func(t *testing.T) {
			t.Parallel()
			if got := endReasonPhrase(tc.reason); got != tc.phrase {
				t.Errorf("endReasonPhrase(%v) = %q, want %q", tc.reason, got, tc.phrase)
			}
		})
	}
}
