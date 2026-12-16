package utils

import "net/netip"

// ipv6BucketBits is the IPv6 prefix one per-IP limit bucket covers: a single device or home router
// owns a whole /64 and can rotate addresses inside it freely.
const ipv6BucketBits = 64

// ClientIPBucket is the identity of a client address for every per-IP limit: an IPv4 address
// (including an IPv4-mapped IPv6 address) is itself, an IPv6 address is its /64 prefix (for example
// "2001:db8:1:2::/64", the zone dropped), and a value that does not parse is used as is.
func ClientIPBucket(ip string) string {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return ip
	}
	addr = addr.Unmap()
	if addr.Is4() {
		return addr.String()
	}
	prefix, err := addr.WithZone("").Prefix(ipv6BucketBits)
	if err != nil {
		return ip
	}
	return prefix.String()
}
