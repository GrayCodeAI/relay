package adapters

import "testing"

func TestDeepSeekImageTokens_AndDimensions(t *testing.T) {
	t.Parallel()
	cases := []struct {
		w, h int
	}{
		{100, 100},
		{544, 544},
		{1280, 720},
		{3840, 2160},
		{8000, 200},
	}
	for _, tc := range cases {
		toks, err := DeepSeekImageTokens(tc.w, tc.h)
		if err != nil {
			t.Fatalf("DeepSeekImageTokens(%dx%d) error: %v", tc.w, tc.h, err)
		}
		if toks <= 2 || toks > 1024 {
			t.Fatalf("DeepSeekImageTokens(%dx%d) = %d out of bounds (2..1024]", tc.w, tc.h, toks)
		}
		dims := DeepSeekRequestImageDimensions(tc.w, tc.h)
		if dims.Width <= 0 || dims.Height <= 0 {
			t.Fatalf("invalid request dimensions for %dx%d: %+v", tc.w, tc.h, dims)
		}
		if tc.w == 544 && dims != (ImageDimensions{Width: 544, Height: 544}) {
			t.Fatalf("expected 544x544 kept unchanged, got %+v", dims)
		}
	}
	if _, err := DeepSeekImageTokens(0, 100); err == nil {
		t.Fatal("expected error for zero width")
	}
}
