package mobile

import "testing"

func TestMobileTunMTU(t *testing.T) {
	t.Setenv("TELEMOST_TUN_MTU", "")
	cases := []struct {
		name  string
		specs string
		want  int
	}{
		{
			name: "telemost on top",
			specs: `[{"name":"mailru","type":"mailru","priority":50},` +
				`{"name":"mailru-2","type":"mailru","priority":50},` +
				`{"name":"telemost","type":"telemost","priority":120},` +
				`{"name":"cupsonline","type":"cupsonline","priority":100}]`,
			want: 1150,
		},
		{
			name:  "wrapped session profile",
			specs: `{"context":"http://#","transports":[{"name":"telemost","type":"telemost","priority":120}]}`,
			want:  1150,
		},
		{
			name: "telemost in standby",
			specs: `[{"name":"mailru","type":"mailru","priority":100},` +
				`{"name":"telemost","type":"telemost","priority":50}]`,
			want: 0,
		},
		{"no telemost", `[{"name":"mailru","type":"mailru","priority":100}]`, 0},
		{"bad json", `{`, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := TunMTU(tc.specs); got != tc.want {
				t.Fatalf("TunMTU = %d, want %d", got, tc.want)
			}
		})
	}
	t.Setenv("TELEMOST_TUN_MTU", "0")
	if got := TunMTU(`[{"name":"telemost","type":"telemost","priority":120}]`); got != 0 {
		t.Fatalf("TELEMOST_TUN_MTU=0: TunMTU = %d, want 0", got)
	}
}

func TestMobileClassicTunMTU(t *testing.T) {
	t.Setenv("TELEMOST_TUN_MTU", "")
	for _, tc := range []struct {
		typ  string
		want int
	}{
		{"telemost", 1150},
		{"Telemost", 1150},
		{"mailru", 0},
		{"yandex", 0},
		{"", 0},
	} {
		if got := ClassicTunMTU(tc.typ); got != tc.want {
			t.Errorf("ClassicTunMTU(%q) = %d, want %d", tc.typ, got, tc.want)
		}
	}
}
