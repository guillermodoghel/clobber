package cardanosign

import "fmt"

// Network is one Cardano network. The demo runs on preprod; mainnet exists in
// the type so a mistaken mainnet configuration fails loudly rather than
// silently deriving a testnet address.
type Network string

const (
	// NetworkPreprod is the Cardano preprod testnet, the demo deployment.
	NetworkPreprod Network = "preprod"
	// NetworkPreview is the Cardano preview testnet.
	NetworkPreview Network = "preview"
	// NetworkMainnet is the Cardano mainnet. The demo never uses it.
	NetworkMainnet Network = "mainnet"
)

// Valid reports whether n is a network this package knows.
func (n Network) Valid() bool {
	switch n {
	case NetworkPreprod, NetworkPreview, NetworkMainnet:
		return true
	}
	return false
}

// networkID is the low nibble of a CIP-19 address header: 0 for every testnet,
// 1 for mainnet.
func (n Network) networkID() byte {
	if n == NetworkMainnet {
		return 1
	}
	return 0
}

// addressHRP is the CIP-5 human readable part for payment addresses.
func (n Network) addressHRP() string {
	if n == NetworkMainnet {
		return "addr"
	}
	return "addr_test"
}

// BlockfrostURL is the default Blockfrost base URL for this network.
func (n Network) BlockfrostURL() string {
	switch n {
	case NetworkMainnet:
		return "https://cardano-mainnet.blockfrost.io/api/v0"
	case NetworkPreview:
		return "https://cardano-preview.blockfrost.io/api/v0"
	default:
		return "https://cardano-preprod.blockfrost.io/api/v0"
	}
}

func (n Network) check() error {
	if !n.Valid() {
		return fmt.Errorf("cardanosign: unknown network %q", string(n))
	}
	return nil
}
