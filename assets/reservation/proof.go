package reservation

const (
	// maxReservationProofSize bounds the raw proof accepted by the verifier.
	maxReservationProofSize = 16 << 20

	// Allow room for the reservation ID, outpoint, and protobuf framing in
	// addition to a maximum-sized proof. This applies only to the proof RPC.
	maxReservationProofMessageSize = maxReservationProofSize + 1024
)
