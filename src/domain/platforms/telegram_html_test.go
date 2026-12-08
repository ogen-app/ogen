package platforms

import "testing"

func TestTelegramHTML(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"empty", "  ", ""},
		{"plain", "Hello there", "Hello there"},
		{"escapes plain text", "a < b && c > d", "a &lt; b &amp;&amp; c &gt; d"},
		{"bold italic strike", "**bold**, *italic*, _also_ and ~~gone~~", "<b>bold</b>, <i>italic</i>, <i>also</i> and <s>gone</s>"},
		{"bold italic", "***both***", "<b><i>both</i></b>"},
		{"link", "Notes: [changelog](https://getogen.com/changelog?a=1&b=2)", `Notes: <a href="https://getogen.com/changelog?a=1&amp;b=2">changelog</a>`},
		{"autolink", "<https://t.me/ogen>", `<a href="https://t.me/ogen">https://t.me/ogen</a>`},
		{"inline code keeps markup literal", "run `a **b** <c>`", "run <code>a **b** &lt;c&gt;</code>"},
		{"escaped marker", `2 \* 3 = 6`, "2 * 3 = 6"},
		{"spoiler", "Spoiler: ||Telegram is next||.", "Spoiler: <tg-spoiler>Telegram is next</tg-spoiler>."},
		{"logical or is not a spoiler", "a || b", "a || b"},
		{"heading", "## What changed", "<b>What changed</b>"},
		{"lists", "- one\n* two\n1. first", "• one\n• two\n1. first"},
		{"quote block", "> first\n> **second**\nafter", "<blockquote>first\n<b>second</b></blockquote>\nafter"},
		{"code fence", "```go\nif a < b {}\n```\ndone", "<pre>if a &lt; b {}</pre>\ndone"},
		{"divider dropped", "one\n\n***\n\ntwo", "one\n\ntwo"},
		{"image keeps alt", "![chart](https://x/y.png)", "chart"},
		{"emphasis leaves a link target alone", "[docs](https://example.com/__release__)", `<a href="https://example.com/__release__">docs</a>`},
		{"a link label is still formatted", "[**docs**](https://example.com/a_b_c)", `<a href="https://example.com/a_b_c"><b>docs</b></a>`},
		{"autolink keeps underscores", "<https://example.com/__x__>", `<a href="https://example.com/__x__">https://example.com/__x__</a>`},
		{"forged placeholder bytes are dropped", "a\x010\x01b", "a0b"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := TelegramHTML(tc.in); got != tc.want {
				t.Fatalf("TelegramHTML(%q)\n got %q\nwant %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestTelegramVisibleLen(t *testing.T) {
	cases := map[string]int{
		"**bold**":                         4,
		"[changelog](https://example.com)": 9,
		"a < b":                            5,
		"||hidden||":                       6,
		"- one":                            5, // "• one"
	}
	for in, want := range cases {
		if got := TelegramVisibleLen(in); got != want {
			t.Errorf("TelegramVisibleLen(%q) = %d, want %d", in, got, want)
		}
	}
}

func TestFlattenDropsSpoilerBars(t *testing.T) {
	if got := FlattenSocialText("Spoiler: ||Telegram is next||"); got != "Spoiler: Telegram is next" {
		t.Fatalf("got %q", got)
	}
}
