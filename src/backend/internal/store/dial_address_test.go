package store

import "testing"

// TestResolveDialableAddress 覆盖反向段 bridge 拨 portal 的地址族选择：
// 首选 hop 引用地址，地址族对拨号方不可达时回退到拨号方可用的目标地址；
// 族未知（域名/空地址）或目标无同族地址时保持首选地址，既有行为不变。
func TestResolveDialableAddress(t *testing.T) {
	dualStack := &Server{Address: "203.0.113.10", Addresses: `["203.0.113.10","2001:db8:2a::10"]`}
	dualStackV6Default := &Server{Address: "2001:db8:2a::10", Addresses: `["2001:db8:2a::10","203.0.113.10"]`}
	v6Only := &Server{Address: "2001:db8:2a::11", Addresses: `["2001:db8:2a::11"]`}
	v4OnlyDialer := &Server{Address: "198.51.100.20", Addresses: `["198.51.100.20"]`}
	v6OnlyDialer := &Server{Address: "2001:db8:2b::20", Addresses: `["2001:db8:2b::20"]`}
	dualStackDialer := &Server{Address: "198.51.100.20", Addresses: `["198.51.100.20","2001:db8:2b::20"]`}
	domainDialer := &Server{Address: "exit.example.com", Addresses: `["exit.example.com"]`}
	domainPlusV4Dialer := &Server{Address: "exit.example.com", Addresses: `["exit.example.com","198.51.100.20"]`}
	emptyDialer := &Server{}

	cases := []struct {
		name     string
		target   *Server
		dialer   *Server
		selected string
		want     string
	}{
		{name: "v4-only dialer falls back to target v4", target: dualStack, dialer: v4OnlyDialer,
			selected: "2001:db8:2a::10", want: "203.0.113.10"},
		{name: "dual-stack dialer keeps selected v6", target: dualStack, dialer: dualStackDialer,
			selected: "2001:db8:2a::10", want: "2001:db8:2a::10"},
		{name: "v6-only dialer falls back to target v6", target: dualStack, dialer: v6OnlyDialer,
			selected: "203.0.113.10", want: "2001:db8:2a::10"},
		{name: "default v6 target still yields v4 candidate", target: dualStackV6Default, dialer: v4OnlyDialer,
			selected: "2001:db8:2a::10", want: "203.0.113.10"},
		{name: "no matching family keeps selected", target: v6Only, dialer: v4OnlyDialer,
			selected: "2001:db8:2a::11", want: "2001:db8:2a::11"},
		{name: "domain-only dialer imposes no family constraint", target: dualStack, dialer: domainDialer,
			selected: "2001:db8:2a::10", want: "2001:db8:2a::10"},
		{name: "domain plus v4 literal constrains to v4", target: dualStack, dialer: domainPlusV4Dialer,
			selected: "2001:db8:2a::10", want: "203.0.113.10"},
		{name: "empty dialer imposes no family constraint", target: dualStack, dialer: emptyDialer,
			selected: "2001:db8:2a::10", want: "2001:db8:2a::10"},
		{name: "invalid selected ref falls back to default then family switch", target: dualStackV6Default,
			dialer: v4OnlyDialer, selected: "192.0.2.99", want: "203.0.113.10"},
		{name: "selected v4 kept for v4-only dialer", target: dualStack, dialer: v4OnlyDialer,
			selected: "203.0.113.10", want: "203.0.113.10"},
		{name: "empty selected uses family-compatible default", target: dualStack, dialer: v4OnlyDialer,
			selected: "", want: "203.0.113.10"},
		{name: "nil dialer keeps selected", target: dualStack, dialer: nil,
			selected: "2001:db8:2a::10", want: "2001:db8:2a::10"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ResolveDialableAddress(tc.target, tc.dialer, tc.selected); got != tc.want {
				t.Fatalf("ResolveDialableAddress = %q, want %q", got, tc.want)
			}
		})
	}
	if got := ResolveDialableAddress(nil, v4OnlyDialer, "2001:db8::1"); got != "" {
		t.Fatalf("nil target = %q, want empty", got)
	}
}
