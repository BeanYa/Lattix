package shared

import "testing"

func TestDeviceIdentityProtocolSafeRoundTrip(t *testing.T) {
	const pub = "abcdef0123456789abcdef01"
	cases := []struct {
		protocol string
		chainID  int64
		want     string
	}{
		{ProtocolVLESS, 0, "device:" + pub},
		{ProtocolVLESS, 7, "device:" + pub + ":7"},
		{ProtocolHysteria2, 3, "device:" + pub + ":3"},
		{ProtocolSocks, 0, "device_" + pub},
		{ProtocolSocks, 7, "device_" + pub + "_7"},
		{ProtocolHTTP, 0, "device_" + pub},
		{ProtocolHTTP, 7, "device_" + pub + "_7"},
	}
	for _, tc := range cases {
		got := FormatDeviceIdentityForProtocol(tc.protocol, pub, tc.chainID)
		if got != tc.want {
			t.Fatalf("FormatDeviceIdentityForProtocol(%s,%d)=%q want %q", tc.protocol, tc.chainID, got, tc.want)
		}
		parsed, ok := ParseDeviceIdentity(got)
		if !ok || parsed.PublicID != pub || parsed.ChainID != tc.chainID {
			t.Fatalf("ParseDeviceIdentity(%q)=%+v,%v", got, parsed, ok)
		}
		if !IsDeviceIdentity(got) {
			t.Fatalf("IsDeviceIdentity(%q)=false", got)
		}
	}
	if _, ok := ParseDeviceIdentity("device_"); ok {
		t.Fatal("empty safe identity must not parse")
	}
	if _, ok := ParseDeviceIdentity("device_foo_bar"); ok {
		t.Fatal("ambiguous safe identity with extra underscore must not parse")
	}
	if _, ok := ParseDeviceIdentity("device:abc:bad"); ok {
		t.Fatal("non-numeric chain must not parse")
	}
}
