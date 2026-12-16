// Copyright 2026 Blink Labs Software
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package peergov

import (
	"context"
	"io"
	"log/slog"
	"net"
	"os"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/blinklabs-io/dingo/connmanager"
	"github.com/blinklabs-io/dingo/event"
	"github.com/blinklabs-io/dingo/topology"
	ouroboros "github.com/blinklabs-io/gouroboros"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
)

// Both nodes dial from their listening port, so each one's connection to
// the other arrives from that port.
const (
	resolvedIdentityRelayPort = 6500
	resolvedIdentityBPPort    = 6501
)

var (
	resolvedIdentityRelayAddr = &net.TCPAddr{
		IP: net.ParseIP("192.0.2.10"), Port: resolvedIdentityRelayPort,
	}
	resolvedIdentityBPAddr = &net.TCPAddr{
		IP: net.ParseIP("192.0.2.20"), Port: resolvedIdentityBPPort,
	}
)

func addrNotAvailableError() error {
	return &net.OpError{
		Op:  "dial",
		Net: "tcp",
		Err: os.NewSyscallError("connect", syscall.EADDRNOTAVAIL),
	}
}

// newResolvedIdentityConnManager returns a connection manager that dials
// from its listening port, as a node with a relay port does.
func newResolvedIdentityConnManager(
	t *testing.T,
	listenPort uint,
	dial func(context.Context, string) (net.Conn, error),
) *connmanager.ConnectionManager {
	t.Helper()
	cm := connmanager.NewConnectionManager(connmanager.ConnectionManagerConfig{
		Logger:             slog.New(slog.NewJSONHandler(io.Discard, nil)),
		OutboundSourcePort: listenPort,
		OutboundDialer:     dial,
	})
	t.Cleanup(func() { _ = cm.Stop(context.Background()) })
	return cm
}

func newResolvedIdentityGovernor(
	t *testing.T,
	cm *connmanager.ConnectionManager,
	bus *event.EventBus,
) *PeerGovernor {
	t.Helper()
	pg := NewPeerGovernor(PeerGovernorConfig{
		Logger:                    slog.New(slog.NewJSONHandler(io.Discard, nil)),
		EventBus:                  bus,
		PromRegistry:              prometheus.NewRegistry(),
		ConnManager:               cm,
		InboundCooldown:           5 * time.Minute,
		DenyDuration:              time.Minute,
		MinHotPeers:               1,
		TargetNumberOfActivePeers: 1,
	})
	cacheDialFamilies(pg, true, false)
	stopCh := make(chan struct{})
	pg.mu.Lock()
	pg.ctx = t.Context()
	pg.stopCh = stopCh
	pg.mu.Unlock()
	return pg
}

// runResolvedIdentityWorker runs the dial worker for peer until it returns
// or the test ends.
func runResolvedIdentityWorker(
	t *testing.T,
	pg *PeerGovernor,
	peer *Peer,
) <-chan struct{} {
	t.Helper()
	pg.mu.Lock()
	stopCh := pg.stopCh
	pg.mu.Unlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		pg.createOutboundConnection(peer, false)
	}()
	t.Cleanup(func() {
		close(stopCh)
		<-done
	})
	return done
}

func resolvedIdentityTopology(
	kind PeerSource,
	host string,
	port uint,
) *topology.TopologyConfig {
	accessPoints := []topology.TopologyConfigP2PAccessPoint{{
		Address: host, Port: port,
	}}
	switch kind {
	case PeerSourceTopologyPublicRoot:
		return &topology.TopologyConfig{
			PublicRoots: []topology.TopologyConfigP2PPublicRoot{{
				AccessPoints: accessPoints, Valency: 1,
			}},
		}
	case PeerSourceTopologyBootstrapPeer:
		return &topology.TopologyConfig{
			BootstrapPeers: []topology.TopologyConfigP2PBootstrapPeer{{
				Address: host, Port: port,
			}},
		}
	default:
		return &topology.TopologyConfig{
			LocalRoots: []topology.TopologyConfigP2PLocalRoot{{
				AccessPoints: accessPoints, Trustable: true, Valency: 1,
			}},
		}
	}
}

func requireOneTopologyPeer(
	t *testing.T,
	pg *PeerGovernor,
	source PeerSource,
) *Peer {
	t.Helper()
	pg.mu.Lock()
	defer pg.mu.Unlock()
	var found *Peer
	for _, peer := range pg.peers {
		if peer != nil && peer.Source == source {
			require.Nil(t, found, "more than one %s peer", source)
			found = peer
		}
	}
	require.NotNil(t, found, "no %s peer", source)
	return found
}

func peerSourceCounts(pg *PeerGovernor) map[PeerSource]int {
	pg.mu.Lock()
	defer pg.mu.Unlock()
	counts := make(map[PeerSource]int)
	for _, peer := range pg.peers {
		if peer != nil {
			counts[peer.Source]++
		}
	}
	return counts
}

// resolvedIdentityInbound registers a full-duplex inbound connection from
// remote with the connection manager, as the listener does before the
// governor handles its arrival, and returns that arrival.
func resolvedIdentityInbound(
	t *testing.T,
	cm *connmanager.ConnectionManager,
	local, remote *net.TCPAddr,
) (*ouroboros.Connection, event.Event) {
	t.Helper()
	server, _ := newGovernorTestConnectionPair(t, ouroboros.ConnectionId{
		LocalAddr: local, RemoteAddr: remote,
	})
	require.True(t, cm.AddConnection(server, true, remote.String()))
	id := server.Id()
	return server, event.Event{
		Type: connmanager.InboundConnectionEventType,
		Data: connmanager.InboundConnectionEvent{
			ConnectionId:         id,
			LocalAddr:            id.LocalAddr,
			RemoteAddr:           id.RemoteAddr,
			NormalizedRemoteAddr: connmanager.NormalizePeerAddr(id.RemoteAddr.String()),
			IsDuplex:             true,
		},
	}
}

func requireEligibilityEvent(
	t *testing.T,
	events <-chan event.Event,
	connId ouroboros.ConnectionId,
) {
	t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case evt := <-events:
			e, ok := evt.Data.(PeerEligibilityChangedEvent)
			if ok && e.Eligible && sameConnectionId(e.ConnectionId, connId) {
				return
			}
		case <-timeout:
			t.Fatal("no eligibility event made the connection a chain selection source")
		}
	}
}

// A block producer's topology peer is a relay given by hostname that did
// not resolve when the topology loaded. The relay then connects in full
// duplex from its listening port. That arrival matches no peer and gets an
// inbound-only entry, which is not a chain selection source. The producer's
// own dial, once the name resolves, would use the same 4-tuple and fail
// with EADDRNOTAVAIL. The topology peer must take the inbound connection
// over instead, keeping its topology source, so the producer follows the
// relay's chain. Public roots and bootstrap peers take the same path.
func TestHostnameTopologyPeerAdoptsInboundFromResolvedAddress(t *testing.T) {
	for _, kind := range []PeerSource{
		PeerSourceTopologyLocalRoot,
		PeerSourceTopologyPublicRoot,
		PeerSourceTopologyBootstrapPeer,
	} {
		t.Run(kind.String(), func(t *testing.T) {
			dns := usePeerDNS(t) // relay.test does not resolve yet
			var collidingDials atomic.Int32
			cm := newResolvedIdentityConnManager(
				t,
				resolvedIdentityBPPort,
				func(_ context.Context, address string) (net.Conn, error) {
					if address == resolvedIdentityRelayAddr.String() {
						collidingDials.Add(1)
						return nil, addrNotAvailableError()
					}
					return nil, syscall.ECONNREFUSED
				},
			)
			bus := event.NewEventBus(nil, nil)
			t.Cleanup(bus.Close)
			_, eligibility := bus.Subscribe(PeerEligibilityChangedEventType)
			pg := newResolvedIdentityGovernor(t, cm, bus)

			pg.LoadTopologyConfig(resolvedIdentityTopology(
				kind, "relay.test", resolvedIdentityRelayPort,
			))
			topologyPeer := requireOneTopologyPeer(t, pg, kind)
			require.Equal(t, "relay.test:6500", topologyPeer.NormalizedAddress)

			server, arrival := resolvedIdentityInbound(
				t, cm, resolvedIdentityBPAddr, resolvedIdentityRelayAddr,
			)
			pg.handleInboundConnectionEvent(arrival)
			require.False(t, pg.IsChainSelectionEligible(server.Id()),
				"precondition: the arrival is attributed to an inbound-only entry")
			require.Equal(t, 1, peerSourceCounts(pg)[PeerSourceInboundConn])

			dns.setAddresses("relay.test", resolvedIdentityRelayAddr.IP)
			done := runResolvedIdentityWorker(t, pg, topologyPeer)
			waitDone(t, done, "the topology peer's dial worker to stop")

			require.True(t, pg.IsChainSelectionEligible(server.Id()),
				"the relay's connection must be a chain selection source")
			requireEligibilityEvent(t, eligibility, server.Id())
			counts := peerSourceCounts(pg)
			require.Zero(t, counts[PeerSourceInboundConn],
				"the inbound-only entry must be merged into the topology peer")
			require.Equal(t, 1, counts[kind])
			pg.mu.Lock()
			require.NotNil(t, topologyPeer.Connection)
			require.True(t, sameConnectionId(topologyPeer.Connection.Id, server.Id()))
			require.Equal(t, kind, topologyPeer.Source)
			require.Equal(t, PeerStateWarm, topologyPeer.State)
			require.Equal(t, topologyPeer.GroupID, topologyPeer.InboundTopologyMatch)
			pg.mu.Unlock()
			require.Zero(t, collidingDials.Load(),
				"the worker must not dial the 4-tuple the inbound holds")
		})
	}
}

// The mirror case on the relay: its local root is the block producer's
// hostname, which did not resolve when the topology loaded. The relay's dial
// resolves the name but the producer is not listening yet. When the producer
// then connects from its listening port, the arrival is the local root's.
func TestHostnameLocalRootMatchesLaterInboundFromResolvedAddress(t *testing.T) {
	dns := usePeerDNS(t) // bp.test does not resolve yet
	dialed := make(chan string, 16)
	cm := newResolvedIdentityConnManager(
		t,
		resolvedIdentityRelayPort,
		func(_ context.Context, address string) (net.Conn, error) {
			dialed <- address
			return nil, syscall.ECONNREFUSED
		},
	)
	bus := event.NewEventBus(nil, nil)
	t.Cleanup(bus.Close)
	pg := newResolvedIdentityGovernor(t, cm, bus)

	pg.LoadTopologyConfig(resolvedIdentityTopology(
		PeerSourceTopologyLocalRoot, "bp.test", resolvedIdentityBPPort,
	))
	localRoot := requireOneTopologyPeer(t, pg, PeerSourceTopologyLocalRoot)
	require.Equal(t, "bp.test:6501", localRoot.NormalizedAddress)

	dns.setAddresses("bp.test", resolvedIdentityBPAddr.IP)
	runResolvedIdentityWorker(t, pg, localRoot)
	select {
	case address := <-dialed:
		require.Equal(t, resolvedIdentityBPAddr.String(), address)
	case <-time.After(10 * time.Second):
		t.Fatal("the local root was not dialed")
	}

	server, arrival := resolvedIdentityInbound(
		t, cm, resolvedIdentityRelayAddr, resolvedIdentityBPAddr,
	)
	pg.handleInboundConnectionEvent(arrival)

	require.True(t, pg.IsChainSelectionEligible(server.Id()),
		"the producer's connection must be a chain selection source")
	require.Zero(t, peerSourceCounts(pg)[PeerSourceInboundConn])
	pg.mu.Lock()
	defer pg.mu.Unlock()
	require.NotNil(t, localRoot.Connection)
	require.True(t, sameConnectionId(localRoot.Connection.Id, server.Id()))
	require.Equal(t, localRoot.GroupID, localRoot.InboundTopologyMatch)
}

// A dial that fails because an inbound connection holds its 4-tuple is not a
// peer failure, also when the dial target is the IP a hostname resolved to
// rather than the peer's NormalizedAddress. The worker waits for the arrival
// to be handled instead of backing off, and the arrival is the topology
// peer's.
func TestHostnameTopologyPeerDialInUseByResolvedInboundWaits(t *testing.T) {
	testPeerDNSWithClock(t, func(t *testing.T) {
		dns := usePeerDNS(t) // relay.test does not resolve yet
		var dials atomic.Int32
		cm := newResolvedIdentityConnManager(
			t,
			resolvedIdentityBPPort,
			func(context.Context, string) (net.Conn, error) {
				dials.Add(1)
				return nil, addrNotAvailableError()
			},
		)
		bus := event.NewEventBus(nil, nil)
		t.Cleanup(bus.Close)
		pg := newResolvedIdentityGovernor(t, cm, bus)

		pg.LoadTopologyConfig(resolvedIdentityTopology(
			PeerSourceTopologyLocalRoot, "relay.test", resolvedIdentityRelayPort,
		))
		localRoot := requireOneTopologyPeer(t, pg, PeerSourceTopologyLocalRoot)

		// The relay's connection is accepted; the governor has not handled
		// its arrival yet.
		server, arrival := resolvedIdentityInbound(
			t, cm, resolvedIdentityBPAddr, resolvedIdentityRelayAddr,
		)
		dns.setAddresses("relay.test", resolvedIdentityRelayAddr.IP)
		done := runResolvedIdentityWorker(t, pg, localRoot)
		synctest.Wait()

		require.Equal(t, int32(1), dials.Load())
		pg.mu.Lock()
		reconnectCount := localRoot.ReconnectCount
		reconnectDelay := localRoot.ReconnectDelay
		pg.mu.Unlock()
		require.Zero(t, reconnectCount,
			"a dial colliding with the inbound on the resolved address is not a peer failure")
		require.Zero(t, reconnectDelay)

		pg.handleInboundConnectionEvent(arrival)
		require.True(t, pg.IsChainSelectionEligible(server.Id()))
		require.Zero(t, peerSourceCounts(pg)[PeerSourceInboundConn])

		time.Sleep(inboundCheckDelay)
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("the worker kept dialing a peer connected in full duplex")
		}
		require.Equal(t, int32(1), dials.Load())
	})
}
