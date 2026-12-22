package doctor

import (
	"fmt"
	"strconv"
	"strings"
)

// reportFence wraps the whole report in one code block. A fenced block survives
// copy-paste verbatim (GitHub renders it as a single code block, preserving
// alignment) and an LLM parses the key:value text unambiguously, which is the
// point: reports are pasted into issues for a maintainer or an LLM to debug
// from. Untrusted stream-derived fields are sanitized (see sanitizeLine) so a
// hostile camera cannot break out of the fence.
const reportFence = "```"

// renderReport returns the paste-ready report for r: one fenced code block of
// plain, sectioned key:value text, no markdown tables. Every PII-bearing field
// (the target, the failure reason, the Server header, the raw fmtp) is already
// redacted in r, and no local file path appears (ListenResult carries none).
//
//nolint:gocritic // hugeParam: Report/Env match renderWalkthrough; called once per run.
func renderReport(r Report, env Env) string {
	var b strings.Builder
	fmt.Fprintln(&b, reportFence)
	fmt.Fprintf(&b, "stream-doctor %s (%s/%s)\n", env.Version, env.OS, env.Arch)
	fmt.Fprintf(&b, "target: %s\n", r.RedactedURL)
	fmt.Fprintf(&b, "result: %s\n", r.Result)
	reportHandshake(&b, &r)
	reportSession(&b, &r)
	writeTracksSection(&b, r.Tracks)
	writeNoAudioSection(&b, &r)
	reportCapture(&b, &r)
	writeListenSection(&b, &r)
	fmt.Fprintln(&b, reportFence)
	return b.String()
}

// reportStepFmt aligns the handshake step lines: name, status, elapsed.
const reportStepFmt = "  %-10s%-6s%s\n"

// reportHandshake writes the handshake step list and, when a step failed, a
// dedicated failure line naming the step and its (already scrubbed) reason. A
// successful CAPTURE step is omitted; its detail is the capture block.
func reportHandshake(b *strings.Builder, r *Report) {
	fmt.Fprintln(b)
	fmt.Fprintln(b, "handshake")
	var failed *HandshakeStep
	for i := range r.Steps {
		s := r.Steps[i]
		if s.Name == stepCapture && s.OK {
			continue
		}
		fmt.Fprintf(b, reportStepFmt, s.Name, stepStatus(s.OK), formatElapsed(s.Elapsed))
		if !s.OK && failed == nil {
			failed = &r.Steps[i]
		}
	}
	if failed != nil {
		// The reason is on its own line, not a table cell, so a long error
		// string stays readable. Detail was scrubbed at failStep.
		fmt.Fprintf(b, "failure: %s - %s\n", failed.Name, failed.Detail)
		if failed.Hint != "" {
			fmt.Fprintf(b, "hint: %s\n", failed.Hint)
		}
	}
}

// reportSession writes the negotiated session block. For an RTSP run it appears
// once DIAL has succeeded; the session timeout and transport are populated by
// SETUP, so those two lines appear only once SETUP has succeeded, never as
// misleading zero values. An HTTP run renders a minimal block instead.
func reportSession(b *strings.Builder, r *Report) {
	if r.Kind == SourceHTTP {
		reportHTTPSession(b, r)
		return
	}
	if !hasStepOK(r.Steps, stepDial) {
		return
	}
	fmt.Fprintln(b)
	fmt.Fprintln(b, "session")
	if r.Session.Server != "" {
		fmt.Fprintf(b, "  server: %s\n", r.Session.Server)
	}
	if r.Session.SDPSessionName != "" {
		fmt.Fprintf(b, "  sdp-name: %s\n", r.Session.SDPSessionName)
	}
	if r.Session.SDPTool != "" {
		fmt.Fprintf(b, "  sdp-tool: %s\n", r.Session.SDPTool)
	}
	fmt.Fprintf(b, "  auth: %s\n", r.Session.AuthScheme)
	setupOK := hasStepOK(r.Steps, stepSetup)
	if setupOK {
		fmt.Fprintf(b, "  session-timeout: %ds\n", int(r.Session.SessionTimeout.Seconds()))
	}
	fmt.Fprintf(b, "  keepalive: %s\n", r.Session.KeepaliveMethod)
	if setupOK {
		fmt.Fprintf(b, "  transport: %s\n", reportTransport(&r.Session, r.AudioTrack.ID))
	}
}

// reportHTTPSession writes the minimal session block for an HTTP progressive
// source once OPEN has succeeded: the scrubbed Server header (when present), the
// auth scheme, and the fixed transport label. There is no SDP, session timeout,
// interleaved channel, or keepalive to report. Gating on stepOpen keeps the
// block absent for a run that failed to open, mirroring the RTSP stepDial gate.
func reportHTTPSession(b *strings.Builder, r *Report) {
	if !hasStepOK(r.Steps, stepOpen) {
		return
	}
	fmt.Fprintln(b)
	fmt.Fprintln(b, "session")
	if r.Source.Server != "" {
		fmt.Fprintf(b, "  server: %s\n", r.Source.Server)
	}
	fmt.Fprintf(b, "  auth: %s\n", r.SourceAuth)
	fmt.Fprintln(b, "  transport: HTTP progressive")
}

// reportCapture writes the capture statistics block, or nothing when capture
// never ran. Malformed and ssrc-resets are library-health counters: a climbing
// malformed count points at a codec or framing mismatch. source-filtered, shown
// only when nonzero, means datagrams arrived from an address other than the
// negotiated peer (an off-path flood or a misconfigured source).
func reportCapture(b *strings.Builder, r *Report) {
	if !r.CaptureShown {
		return
	}
	c := r.Capture
	fmt.Fprintln(b)
	fmt.Fprintf(b, "capture: track %d, window %s, ended %s\n",
		r.AudioTrack.ID, r.Window, endReasonPhrase(r.Reason))
	fmt.Fprintf(b, "  packets: %d\n", c.Packets)
	fmt.Fprintf(b, "  bytes: %d\n", c.Bytes)
	if c.WireBytes > 0 {
		fmt.Fprintf(b, "  wire-bytes: %d\n", c.WireBytes)
	}
	fmt.Fprintf(b, "  lost: %d (%.2f%%)\n", c.Lost, c.LossRatio*100)
	fmt.Fprintf(b, "  duplicates: %d\n", c.Duplicates)
	fmt.Fprintf(b, "  malformed: %d\n", c.Malformed)
	fmt.Fprintf(b, "  ssrc-resets: %d\n", c.SSRCResets)
	// Shown only when nonzero: it is zero for every source that does not
	// source-filter (TCP, HTTP), so an always-present line would be noise.
	if c.SourceFiltered > 0 {
		fmt.Fprintf(b, "  source-filtered: %d\n", c.SourceFiltered)
	}
	fmt.Fprintf(b, "  max-gap: %d\n", c.MaxGap)
	// Shown only when nonzero, like source-filtered: most sources never have one.
	if c.MediaGaps > 0 {
		fmt.Fprintf(b, "  media-gap: %s\n", mediaGapCell(&c))
	}
	fmt.Fprintf(b, "  bitrate: %.1f kbit/s\n", c.Bitrate/1000)
	if c.WireBytes > 0 {
		fmt.Fprintf(b, "  wire-bitrate: %.1f kbit/s\n", c.WireBitrate/1000)
	}
	fmt.Fprintf(b, "  jitter: %.2f ms\n", c.JitterMS)
	fmt.Fprintf(b, "  last-frame: %s\n", lastFrameCell(&c))
	// The sender clock is an RTCP construct; an HTTP progressive source has no
	// sender report, so the line is omitted rather than always reading "none".
	if r.Kind != SourceHTTP {
		fmt.Fprintf(b, "  sender-clock: %s\n", senderClockCell(&c))
	}
}

// endReasonPhrase maps an EndReason to the report's longer prose phrase. It is
// distinct from EndReason.String, which renders the walkthrough's short label.
func endReasonPhrase(r EndReason) string {
	switch r {
	case EndCompleted:
		return endReasonCompletedLabel
	case EndWatchdog:
		return "silence (read timeout)"
	case EndTeardown:
		return "server teardown"
	case EndDisconnect:
		return endReasonDisconnectLabel
	case EndCancelled:
		return endReasonCancelledLabel
	case EndTruncated:
		return "truncated (capture cap)"
	case EndStreamEnded:
		return "stream ended (EOF)"
	default:
		return unknownLabel
	}
}

// channelsLabel renders a channel count as "mono", "stereo", or "Nch". Used by
// writeListenSection.
func channelsLabel(n int) string {
	switch n {
	case 1:
		return "mono"
	case 2:
		return "stereo"
	default:
		return strconv.Itoa(n) + "ch"
	}
}
