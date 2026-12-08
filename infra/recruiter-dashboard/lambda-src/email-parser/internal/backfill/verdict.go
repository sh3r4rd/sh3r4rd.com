package backfill

import (
	"bytes"
	"errors"
	"net/mail"
	"net/textproto"
	"regexp"
	"strings"
)

// Verdict is what the SES verdict headers in a stored email say about it. It mirrors
// the Lambda's rule (handler.evaluateVerdicts), which reads the same verdicts from the
// SES event instead of the headers.
type Verdict int

const (
	// VerdictPass: no verdict header says FAIL (or the headers are absent).
	VerdictPass Verdict = iota
	// VerdictRejected: SPF, DKIM or spam FAIL. Archived in archive/raw/, never parsed.
	VerdictRejected
	// VerdictVirus: virus FAIL. Never archived.
	VerdictVirus
)

// String returns a short label for counts and logs.
func (v Verdict) String() string {
	switch v {
	case VerdictRejected:
		return "rejected"
	case VerdictVirus:
		return "virus"
	default:
		return "pass"
	}
}

// authResultRe matches a clause of an Authentication-Results value that starts with
// "spf=<result>" or "dkim=<result>". It is applied to one ";"-separated clause at a time,
// anchored at its start, so a property such as header.i=dkim=pass@example.com is never
// read as a result (see authResultClauses).
var authResultRe = regexp.MustCompile(`(?i)^(spf|dkim)\s*=\s*([a-z]+)\b`)

// VerdictFromHeaders reads the verdicts SES writes into every message it stores when
// scanning is enabled (scan_enabled = true in modules/ses):
//
//   - X-SES-Spam-Verdict and X-SES-Virus-Verdict: PASS, FAIL, GRAY or PROCESSING_FAILED.
//   - Authentication-Results whose authserv-id is amazonses.com: spf=… and dkim=….
//
// Only an explicit FAIL rejects, as in the Lambda. SES prepends its headers, so only the
// first copy of each verdict header and the first amazonses.com Authentication-Results are
// read: SES doesn't strip copies a sender put in their own message, and those always come
// after SES's. SPF fails on spf=fail. DKIM fails when at least one signature is dkim=fail
// and none is dkim=pass. Authentication-Results headers added by other servers (for
// example inside forwarded mail) are ignored.
//
// It returns ErrUnreadableHeaders when the header block can't be parsed: a verdict that
// can't be read is never taken as a pass, since a virus FAIL may be among the headers.
func VerdictFromHeaders(raw []byte) (Verdict, error) {
	msg, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return VerdictPass, ErrUnreadableHeaders
	}

	if firstIsFail(msg.Header, "X-SES-Virus-Verdict") {
		return VerdictVirus, nil
	}

	rejected := firstIsFail(msg.Header, "X-SES-Spam-Verdict")

	if value, ok := firstSESAuthResults(msg.Header); ok {
		dkimPass, dkimFail := false, false
		for _, clause := range authResultClauses(value) {
			m := authResultRe.FindStringSubmatch(clause)
			if m == nil {
				continue
			}
			method, result := strings.ToLower(m[1]), strings.ToLower(m[2])
			switch {
			case method == "spf" && result == "fail":
				rejected = true
			case method == "dkim" && result == "pass":
				dkimPass = true
			case method == "dkim" && result == "fail":
				dkimFail = true
			}
		}
		if dkimFail && !dkimPass {
			rejected = true
		}
	}

	if rejected {
		return VerdictRejected, nil
	}
	return VerdictPass, nil
}

// ErrUnreadableHeaders means a message's header block couldn't be parsed. Its text never
// includes the headers, so it is safe to print.
var ErrUnreadableHeaders = errors.New("unreadable headers")

// firstIsFail reports whether the first value of the named header is FAIL
// (case-insensitive). Later copies were written by the sender, not SES.
func firstIsFail(h mail.Header, name string) bool {
	values := h[textproto.CanonicalMIMEHeaderKey(name)]
	return len(values) > 0 && strings.EqualFold(strings.TrimSpace(values[0]), "FAIL")
}

// authResultClauses splits an Authentication-Results value into its top-level
// ";"-separated clauses (RFC 8601), trimmed. Comments in parentheses (nested ones
// included) and quoted strings are dropped first, so a ";" or "spf=" inside them can't
// start a clause. The first clause is the authserv-id.
func authResultClauses(value string) []string {
	var b strings.Builder
	depth, quoted, escaped := 0, false, false
	for _, r := range value {
		switch {
		case escaped:
			escaped = false
		case (quoted || depth > 0) && r == '\\':
			escaped = true
		case quoted:
			if r == '"' {
				quoted = false
			}
		case r == '(':
			depth++
		case depth > 0:
			if r == ')' {
				depth--
			}
		case r == '"':
			quoted = true
		default:
			b.WriteRune(r)
		}
	}
	clauses := strings.Split(b.String(), ";")
	for i, c := range clauses {
		clauses[i] = strings.TrimSpace(c)
	}
	return clauses
}

// firstSESAuthResults returns the first Authentication-Results value whose authserv-id
// is amazonses.com. Later ones with that id were written by the sender.
func firstSESAuthResults(h mail.Header) (string, bool) {
	for _, value := range h["Authentication-Results"] {
		authservID, _, _ := strings.Cut(strings.TrimSpace(value), ";")
		if strings.EqualFold(strings.TrimSpace(authservID), "amazonses.com") {
			return value, true
		}
	}
	return "", false
}
