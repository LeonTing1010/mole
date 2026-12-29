package core

// These inbound tags are confined to loopback. The documentation addresses
// are intercepted by the node and can only reach its size-checked echo.
type MasqueTarget struct {
	Tag           string
	Port          int
	Network, Host string
	TargetPort    int
}

func MasqueTargets() [4]MasqueTarget {
	return [4]MasqueTarget{
		{"ip-exit4", 8105, "tcp", "1.1.1.1", 443},
		{"ip-exit6", 8106, "tcp", "2606:4700:4700::1111", 443},
		{"ip-mtu4", 8107, "udp", "192.0.2.7", 18443},
		{"ip-mtu6", 8108, "udp", "2001:db8::7", 18443},
	}
}
