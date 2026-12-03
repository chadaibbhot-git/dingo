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

package leios

import (
	"encoding/hex"
	"math/big"
	"sync/atomic"
	"testing"

	lcommon "github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/stretchr/testify/require"
)

// atomicEpochProvider is a fakeEpochProvider whose current epoch a test can
// advance while the manager runs.
type atomicEpochProvider struct {
	currentEpoch atomic.Uint64
}

func (p *atomicEpochProvider) CurrentEpoch() uint64 {
	return p.currentEpoch.Load()
}

func (p *atomicEpochProvider) EpochForSlot(slot uint64) (uint64, error) {
	return slot / testSlotsPerEpoch, nil
}

// withOnChainCommitteeKeys registers every fixture member's key with a valid
// proof of possession, as ValidateDijkstraCertificate requires.
func withOnChainCommitteeKeys(t *testing.T) func(
	*managerFixture,
	*VoteManagerConfig,
) {
	return func(f *managerFixture, cfg *VoteManagerConfig) {
		keys := make(map[string]*lcommon.LeiosKey, len(f.members))
		for _, member := range f.members {
			key := f.keys[member.VoterId]
			proof, err := signWithDST(key, key.PublicKeyBytes(), LeiosPoPDST)
			require.NoError(t, err)
			keys[hex.EncodeToString(member.PoolKeyHash)] = &lcommon.LeiosKey{
				PublicKey:       key.PublicKeyBytes(),
				PossessionProof: proof,
			}
		}
		cfg.KeyProvider = &fakeLeiosKeyProvider{keys: keys}
	}
}

// signCertificate returns the signer bitfield and aggregate signature of the
// given voters over message.
func signCertificate(
	t *testing.T,
	f *managerFixture,
	message []byte,
	voterIDs ...uint64,
) ([]byte, []byte) {
	t.Helper()
	signers := make([]byte, lcommon.LeiosSignerBitfieldSize(10))
	signatures := make([][]byte, 0, len(voterIDs))
	for _, voterID := range voterIDs {
		signature, err := SignVote(f.keys[voterID], message)
		require.NoError(t, err)
		signatures = append(signatures, signature)
		signers[voterID/8] |= 1 << (7 - voterID%8)
	}
	aggregate, err := AggregateSignatures(signatures)
	require.NoError(t, err)
	return signers, aggregate
}

// The fixture committee for epoch 5 is seated from snapshot epoch 3 with
// stakes 100, 90, ..., 10 (550 total active stake). Voters 0-3 hold 340, a
// signer share of about 0.618: below a 3/4 threshold, above 11/20.
var thresholdChangeSigners = []uint64{0, 1, 2, 3}

// TestVoteManagerCertificateQuorumUsesCertificateEpochThreshold checks that
// a certificate is held to the quorum threshold of the protocol parameters
// in force in its own epoch, not that of the snapshot epoch that seated the
// committee. The Haskell node's Dijkstra forecast takes the committee from
// the snapshot and the threshold from the current parameters; on the Leios
// prototype network a threshold lowered at an epoch boundary otherwise
// rejects certificates the rest of the network accepts.
func TestVoteManagerCertificateQuorumUsesCertificateEpochThreshold(
	t *testing.T,
) {
	t.Parallel()
	fixture := newManagerFixture(t, withOnChainCommitteeKeys(t))
	fixture.params.setTauForEpoch(3, big.NewRat(3, 4))
	fixture.params.setTauForEpoch(5, big.NewRat(11, 20))

	message := []byte("certificate message")
	signers, aggregate := signCertificate(
		t, fixture, message, thresholdChangeSigners...,
	)
	require.NoError(t, fixture.mgr.ValidateDijkstraCertificate(
		5, signers, aggregate, message,
	))

	// A threshold raised at the boundary is enforced the same way.
	raised := newManagerFixture(t, withOnChainCommitteeKeys(t))
	raised.params.setTauForEpoch(3, big.NewRat(11, 20))
	raised.params.setTauForEpoch(5, big.NewRat(3, 4))
	signers, aggregate = signCertificate(
		t, raised, message, thresholdChangeSigners...,
	)
	require.ErrorIs(t, raised.mgr.ValidateDijkstraCertificate(
		5, signers, aggregate, message,
	), ErrQuorumNotMet)
}

// TestVoteManagerCertificateQuorumThresholdRefreshedAtEpoch checks that a
// committee computed before the ledger reached its epoch -- whose threshold
// could only be resolved from the latest parameters then known -- has its
// threshold resolved again once the ledger enters the epoch and the
// boundary has stored that epoch's parameters, instead of keeping the
// pre-boundary value for the rest of the epoch.
func TestVoteManagerCertificateQuorumThresholdRefreshedAtEpoch(
	t *testing.T,
) {
	t.Parallel()
	epochs := &atomicEpochProvider{}
	epochs.currentEpoch.Store(4)
	fixture := newManagerFixture(
		t,
		withOnChainCommitteeKeys(t),
		func(f *managerFixture, cfg *VoteManagerConfig) {
			cfg.EpochProvider = epochs
		},
	)
	fixture.params.setTauForEpoch(3, big.NewRat(3, 4))

	// Seated while the ledger is still in epoch 4: only the 3/4 row exists.
	message := []byte("certificate message")
	signers, aggregate := signCertificate(
		t, fixture, message, thresholdChangeSigners...,
	)
	require.ErrorIs(t, fixture.mgr.ValidateDijkstraCertificate(
		5, signers, aggregate, message,
	), ErrQuorumNotMet)

	// The boundary into epoch 5 enacts 11/20.
	fixture.params.setTauForEpoch(5, big.NewRat(11, 20))
	epochs.currentEpoch.Store(5)
	require.NoError(t, fixture.mgr.ValidateDijkstraCertificate(
		5, signers, aggregate, message,
	))

	// The finalized threshold is memoized: a later change of the stored
	// value (which the ledger never makes within an epoch) is not re-read.
	fixture.params.setTauForEpoch(5, big.NewRat(3, 4))
	require.NoError(t, fixture.mgr.ValidateDijkstraCertificate(
		5, signers, aggregate, message,
	))
}

// TestVoteManagerQuorumThresholdLookupFailureIsNotVerdict checks that a
// failed threshold lookup for the certificate's epoch is reported as a local
// failure, not a verdict on the certificate.
func TestVoteManagerQuorumThresholdLookupFailureIsNotVerdict(t *testing.T) {
	t.Parallel()
	fixture := newManagerFixture(t, withOnChainCommitteeKeys(t))
	message := []byte("certificate message")
	signers, aggregate := signCertificate(
		t, fixture, message, thresholdChangeSigners...,
	)
	fixture.params.mu.Lock()
	fixture.params.tau = nil
	fixture.params.mu.Unlock()
	err := fixture.mgr.ValidateDijkstraCertificate(
		5, signers, aggregate, message,
	)
	require.ErrorIs(t, err, ErrInvalidQuorumStakeThreshold)
	require.NotErrorIs(t, err, ErrInvalidCertificate)
}
