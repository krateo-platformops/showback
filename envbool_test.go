package main

import "testing"

func TestEnvBoolStrict(t *testing.T) {
	cases := []struct {
		val     string
		want    bool
		wantErr bool
	}{
		{"", false, false}, {"true", true, false}, {"false", false, false},
		{"1", false, true}, {"t", false, true}, {"T", false, true}, {"TRUE", false, true}, {"0", false, true}, {"yes", false, true}, {" true", false, true},
	}
	for _, c := range cases {
		t.Setenv("SB_TEST_BOOL", c.val)
		got, err := envBoolStrict("SB_TEST_BOOL")
		if (err != nil) != c.wantErr || got != c.want {
			t.Errorf("%q: got %v, %v; want %v, error %v", c.val, got, err, c.want, c.wantErr)
		}
	}
}
