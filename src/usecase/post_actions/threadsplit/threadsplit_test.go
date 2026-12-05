package threadsplit

import (
	"errors"
	"strings"
	"testing"

	"github.com/ogen-app/ogen/src/domain/platforms"
)

func TestBody(t *testing.T) {
	para := strings.TrimSpace(strings.Repeat("Every sentence in this post is short. ", 8))

	t.Run("breaks a long body at its paragraphs, keeping every word", func(t *testing.T) {
		in := para + "\n\n" + para + "\n\n" + para
		body, n, err := Body(in, 500)
		if err != nil {
			t.Fatal(err)
		}
		if n != 3 {
			t.Fatalf("posts = %d, want 3", n)
		}
		if want := para + "\n\n***\n\n" + para + "\n\n***\n\n" + para; body != want {
			t.Fatalf("body = %q, want %q", body, want)
		}
		if got, want := strings.Fields(strings.ReplaceAll(body, "***", "")), strings.Fields(in); strings.Join(got, " ") != strings.Join(want, " ") {
			t.Fatal("words changed")
		}
	})

	t.Run("keeps the author's dividers", func(t *testing.T) {
		in := "One.\n\n***\n\nTwo."
		body, n, err := Body(in, 500)
		if err != nil || n != 2 || body != in {
			t.Fatalf("Body = %q, %d, %v; want the body as it is, 2, nil", body, n, err)
		}
	})

	t.Run("counts one post for a body that fits", func(t *testing.T) {
		body, n, err := Body("Short and sweet.", 280)
		if err != nil || n != 1 || body != "Short and sweet." {
			t.Fatalf("Body = %q, %d, %v; want the body as it is, 1, nil", body, n, err)
		}
	})

	t.Run("leaves the body alone without a limit", func(t *testing.T) {
		in := para + "\n\n" + para
		body, n, err := Body(in, 0)
		if err != nil || n != 1 || body != in {
			t.Fatalf("Body = %q, %d, %v; want the body as it is, 1, nil", body, n, err)
		}
	})

	t.Run("refuses more posts than a thread holds", func(t *testing.T) {
		in := strings.TrimSpace(strings.Repeat(strings.Repeat("word ", 50)+"\n\n", 30))
		_, n, err := Body(in, 280)
		tooLong, ok := errors.AsType[*TooLongError](err)
		if !ok {
			t.Fatalf("err = %v, want *TooLongError", err)
		}
		if maxPosts := platforms.GlobalLimits().MaxThreadSegments; tooLong.Max != maxPosts || tooLong.Posts != n || n <= maxPosts {
			t.Fatalf("TooLongError = %+v with n = %d, want Posts = n > Max = %d", tooLong, n, maxPosts)
		}
	})
}
