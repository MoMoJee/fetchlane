package baidu

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"strings"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

type dnsAnswer struct {
	ips     []netip.Addr
	expires time.Time
}

// Linux reads the configured recursive resolvers so the bound is the actual
// answer TTL, including CNAMEs. Without TTL visibility, pinned pools are skipped.
func resolveCDN(ctx context.Context, host string) (dnsAnswer, error) {
	config, err := os.ReadFile("/etc/resolv.conf")
	if err != nil {
		return dnsAnswer{}, err
	}
	name, err := dnsmessage.NewName(strings.TrimSuffix(host, ".") + ".")
	if err != nil {
		return dnsAnswer{}, err
	}
	for line := range strings.SplitSeq(string(config), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "nameserver" {
			continue
		}
		ip, err := netip.ParseAddr(fields[1])
		if err != nil {
			continue
		}
		server := net.JoinHostPort(ip.String(), "53")
		var result dnsAnswer
		for _, record := range []dnsmessage.Type{dnsmessage.TypeA, dnsmessage.TypeAAAA} {
			answer, err := queryCDN(ctx, server, name, record)
			if err != nil {
				continue
			}
			result.ips = append(result.ips, answer.ips...)
			if result.expires.IsZero() || !answer.expires.IsZero() && answer.expires.Before(result.expires) {
				result.expires = answer.expires
			}
		}
		if len(result.ips) > 0 {
			return result, nil
		}
	}
	return dnsAnswer{}, errors.New("CDN DNS returned no usable TTL-bearing answer")
}

func queryCDN(ctx context.Context, server string, name dnsmessage.Name, record dnsmessage.Type) (dnsAnswer, error) {
	var seed [2]byte
	if _, err := rand.Read(seed[:]); err != nil {
		return dnsAnswer{}, err
	}
	id := binary.BigEndian.Uint16(seed[:])
	request := dnsmessage.Message{Header: dnsmessage.Header{ID: id, RecursionDesired: true}, Questions: []dnsmessage.Question{{Name: name, Type: record, Class: dnsmessage.ClassINET}}}
	data, err := request.Pack()
	if err != nil {
		return dnsAnswer{}, err
	}
	for _, network := range []string{"udp", "tcp"} {
		reply, err := exchangeCDN(ctx, network, server, data)
		if err != nil {
			return dnsAnswer{}, err
		}
		var response dnsmessage.Message
		if err := response.Unpack(reply); err != nil {
			return dnsAnswer{}, err
		}
		if response.ID != id || !response.Response || response.RCode != dnsmessage.RCodeSuccess || len(response.Questions) != 1 || response.Questions[0] != request.Questions[0] {
			return dnsAnswer{}, errors.New("unexpected CDN DNS response")
		}
		if response.Truncated {
			continue
		}
		allowed := map[dnsmessage.Name]bool{name: true}
		minTTL := uint32(300)
		for i := 0; i < len(response.Answers); i++ {
			if i > 16 {
				break
			}
			for _, answer := range response.Answers {
				if v, ok := answer.Body.(*dnsmessage.CNAMEResource); ok && allowed[answer.Header.Name] {
					allowed[v.CNAME] = true
					minTTL = min(minTTL, answer.Header.TTL)
				}
			}
		}
		var result dnsAnswer
		for _, answer := range response.Answers {
			if !allowed[answer.Header.Name] {
				continue
			}
			switch v := answer.Body.(type) {
			case *dnsmessage.AResource:
				result.ips = append(result.ips, netip.AddrFrom4(v.A))
			case *dnsmessage.AAAAResource:
				result.ips = append(result.ips, netip.AddrFrom16(v.AAAA))
			default:
				continue
			}
			minTTL = min(minTTL, answer.Header.TTL)
		}
		if len(result.ips) > 0 {
			result.expires = time.Now().Add(time.Duration(minTTL) * time.Second)
		}
		return result, nil
	}
	return dnsAnswer{}, errors.New("truncated CDN DNS response")
}

func exchangeCDN(ctx context.Context, network, server string, data []byte) ([]byte, error) {
	dialer := net.Dialer{Timeout: 2 * time.Second}
	conn, err := dialer.DialContext(ctx, network, server)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	if network == "udp" {
		if _, err := conn.Write(data); err != nil {
			return nil, err
		}
		raw := make([]byte, 4096)
		n, err := conn.Read(raw)
		return raw[:n], err
	}
	framed := binary.BigEndian.AppendUint16(nil, uint16(len(data)))
	if _, err := conn.Write(append(framed, data...)); err != nil {
		return nil, err
	}
	var size [2]byte
	if _, err := io.ReadFull(conn, size[:]); err != nil {
		return nil, err
	}
	raw := make([]byte, binary.BigEndian.Uint16(size[:]))
	_, err = io.ReadFull(conn, raw)
	return raw, err
}
