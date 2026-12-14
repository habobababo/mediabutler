package main

import (
	"strings"
	"testing"
)

func TestHosterReason(t *testing.T) {
	for in, want := range map[string]string{
		`<div class="err">You have reached the download-limit: 200000 Mb for last 2 days</div>`: "Download-Limit",
		`<b>You have reached your daily <i>download limit</i></b>`:                              "Download-Limit",
		`Daily limit exceeded`:                                                "Download-Limit",
		`Bandwidth limit has been reached.`:                                   "Download-Limit",
		`Not enough traffic left`:                                             "Download-Limit",
		`You have to wait 2 hours, 10 minutes`:                                "Wartezeit",
		`Too many connections from your IP`:                                   "gleichzeitige",
		`Premium: no download limit, unlimited`:                               "",
		`<script>var a="download limit reached"</script><p>Download file</p>`: "",
	} {
		got := hosterReason(in)
		if (want == "") != (got == "") || !strings.Contains(got, want) {
			t.Errorf("%q -> %q, erwartet %q", in, got, want)
		}
	}
}
