package backfill

import "testing"

func TestVerdictFromHeaders(t *testing.T) {
	const body = "\r\nHello\r\n"
	const base = "From: a@example.com\r\nTo: b@example.org\r\nSubject: hi\r\n"
	tests := []struct {
		name    string
		headers string
		want    Verdict
	}{
		{"no SES headers", "", VerdictPass},
		{"all pass (real archive shape)", "X-SES-Spam-Verdict: PASS\r\nX-SES-Virus-Verdict: PASS\r\nAuthentication-Results: amazonses.com; spf=pass (spfCheck: domain allowed) smtp.mailfrom=example.com; dkim=pass header.i=@example.com; dmarc=pass header.from=example.com;\r\n", VerdictPass},
		{"spam fail", "X-SES-Spam-Verdict: FAIL\r\n", VerdictRejected},
		{"spam fail lowercase", "X-SES-Spam-Verdict: fail\r\n", VerdictRejected},
		{"spam gray is not a failure", "X-SES-Spam-Verdict: GRAY\r\n", VerdictPass},
		{"virus fail", "X-SES-Virus-Verdict: FAIL\r\n", VerdictVirus},
		{"virus beats spam", "X-SES-Spam-Verdict: FAIL\r\nX-SES-Virus-Verdict: FAIL\r\n", VerdictVirus},
		{"real virus FAIL above a forged PASS", "X-SES-Virus-Verdict: FAIL\r\nX-SES-Virus-Verdict: PASS\r\n", VerdictVirus},
		{"real spam FAIL above a forged PASS", "X-SES-Spam-Verdict: FAIL\r\nX-SES-Spam-Verdict: PASS\r\n", VerdictRejected},
		{"forged virus FAIL below the real PASS", "X-SES-Virus-Verdict: PASS\r\nX-SES-Virus-Verdict: FAIL\r\n", VerdictPass},
		{"forged spam FAIL below the real PASS", "X-SES-Spam-Verdict: PASS\r\nX-SES-Spam-Verdict: FAIL\r\n", VerdictPass},
		{"forged amazonses.com results below the real ones", "Authentication-Results: amazonses.com; spf=pass; dkim=pass\r\nAuthentication-Results: amazonses.com; spf=fail; dkim=fail\r\n", VerdictPass},
		{"spf fail", "Authentication-Results: amazonses.com; spf=fail smtp.mailfrom=example.com; dkim=pass header.i=@example.com\r\n", VerdictRejected},
		{"spf softfail is not FAIL", "Authentication-Results: amazonses.com; spf=softfail smtp.mailfrom=example.com; dkim=pass\r\n", VerdictPass},
		{"dkim fail with no pass", "Authentication-Results: amazonses.com; spf=pass; dkim=fail header.i=@example.com\r\n", VerdictRejected},
		{"dkim fail plus a passing signature", "Authentication-Results: amazonses.com; spf=pass; dkim=fail header.i=@a.example; dkim=pass header.i=@b.example\r\n", VerdictPass},
		{"other server's results are ignored", "Authentication-Results: mx.google.com; spf=fail smtp.mailfrom=x; dkim=fail\r\nAuthentication-Results: amazonses.com; spf=pass; dkim=pass\r\n", VerdictPass},
		{"case-insensitive authserv-id", "Authentication-Results: AmazonSES.com; spf=FAIL\r\n", VerdictRejected},
		// Properties, comments and quoted strings are not results: only the method=result
		// that starts a ";"-separated clause counts.
		{"dkim=pass inside header.i doesn't rescue a dkim fail", "Authentication-Results: amazonses.com; spf=pass; dkim=fail header.i=dkim=pass@example.com\r\n", VerdictRejected},
		{"spf=fail inside header.i doesn't reject", "Authentication-Results: amazonses.com; spf=pass; dkim=pass header.i=spf=fail@example.com\r\n", VerdictPass},
		{"dkim=fail inside smtp.mailfrom doesn't reject", "Authentication-Results: amazonses.com; spf=pass smtp.mailfrom=dkim=fail@example.com; dkim=pass\r\n", VerdictPass},
		{"results inside a comment are ignored", "Authentication-Results: amazonses.com; spf=pass (spfCheck: spf=fail; dkim=fail (nested)) smtp.mailfrom=example.com; dkim=pass\r\n", VerdictPass},
		{"results inside a quoted string are ignored", "Authentication-Results: amazonses.com; spf=pass smtp.mailfrom=\"x; spf=fail\"@example.com; dkim=pass\r\n", VerdictPass},
		{"spaces around =", "Authentication-Results: amazonses.com; spf = fail; dkim=pass\r\n", VerdictRejected},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw := []byte(tt.headers + base + body)
			got, err := VerdictFromHeaders(raw)
			if err != nil {
				t.Fatalf("VerdictFromHeaders() error = %v", err)
			}
			if got != tt.want {
				t.Errorf("VerdictFromHeaders() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestVerdictFromHeaders_UnreadableHeadersAreAnError(t *testing.T) {
	for name, raw := range map[string]string{
		"not an email":                   "not an email at all",
		"virus FAIL then a garbled line": "X-SES-Virus-Verdict: FAIL\r\nno-colon-line here\r\nFrom: a@example.com\r\n\r\nbody",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := VerdictFromHeaders([]byte(raw)); err != ErrUnreadableHeaders {
				t.Errorf("error = %v, want ErrUnreadableHeaders (never a pass)", err)
			}
		})
	}
}
