package service

import (
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/fil-forge/filecoin-services/go/bindings"
	"github.com/fil-forge/filecoin-services/go/eip712"
	"github.com/fil-forge/piri-signing-service/pkg/inprocess"
	signingservice "github.com/fil-forge/piri-signing-service/pkg/signer"
	"github.com/stretchr/testify/require"

	appconfig "github.com/fil-forge/piri/pkg/config/app"
	"github.com/fil-forge/piri/pkg/pdp/smartcontracts"
)

// FWSS takes the payee of a new data set from the registry and checks the
// payer's CreateDataSet signature against it, so piri has to sign for the
// registry payee even when it is not the node's own address.
func TestCreateDataSetCallSignsForTheRegistryPayee(t *testing.T) {
	payerKey, err := crypto.GenerateKey() // throwaway key, test only
	require.NoError(t, err)
	chainID := big.NewInt(31337)
	serviceAddr := common.HexToAddress("0x00000000000000000000000000000000000000a1")
	owner := common.HexToAddress("0x00000000000000000000000000000000000000aa")
	payee := common.HexToAddress("0x00000000000000000000000000000000000000bb")
	nonce := big.NewInt(42)

	svc := &PDPService{
		cfg: appconfig.PDPServiceConfig{
			OwnerAddress: owner,
			PayerAddress: crypto.PubkeyToAddress(payerKey.PublicKey),
			Contracts:    appconfig.ContractAddresses{Service: serviceAddr},
		},
		address:          owner,
		signingService:   inprocess.New(signingservice.NewSigner(payerKey, chainID, serviceAddr)),
		edc:              eip712.NewExtraDataEncoder(),
		verifierContract: abiVerifier{},
		registryContract: &mockRegistry{
			isRegistered: true,
			providerInfo: &smartcontracts.ProviderInfo{ID: big.NewInt(1), ServiceProvider: owner, Payee: payee},
		},
		serviceContract: &mockServiceContract{approved: true},
	}

	data, err := svc.createDataSetCall(t.Context(), nonce)
	require.NoError(t, err)

	signer := recoverCreateDataSetSigner(t, data, chainID, serviceAddr, payee)
	require.Equal(t, crypto.PubkeyToAddress(payerKey.PublicKey), signer)
}

func TestCreateDataSetCallRequiresRegistration(t *testing.T) {
	svc := &PDPService{
		registryContract: &mockRegistry{isRegistered: false},
	}
	_, err := svc.createDataSetCall(t.Context(), big.NewInt(1))
	require.ErrorContains(t, err, "provider is not registered")
}

// recoverCreateDataSetSigner unpacks createDataSet calldata and recovers who
// signed its extraData the way FWSS checks it: an EIP-712 CreateDataSet over
// the client data set ID, the given payee and the metadata.
func recoverCreateDataSetSigner(t *testing.T, data []byte, chainID *big.Int, serviceAddr, payee common.Address) common.Address {
	t.Helper()
	verifierABI, err := bindings.PDPVerifierMetaData.GetAbi()
	require.NoError(t, err)
	method := verifierABI.Methods["createDataSet"]
	require.Equal(t, method.ID, data[:4])
	args, err := method.Inputs.Unpack(data[4:])
	require.NoError(t, err)
	require.Equal(t, serviceAddr, args[0].(common.Address))
	extraData := args[1].([]byte)

	addressType, err := abi.NewType("address", "", nil)
	require.NoError(t, err)
	uint256Type, err := abi.NewType("uint256", "", nil)
	require.NoError(t, err)
	stringsType, err := abi.NewType("string[]", "", nil)
	require.NoError(t, err)
	bytesType, err := abi.NewType("bytes", "", nil)
	require.NoError(t, err)
	decoded, err := abi.Arguments{
		{Type: addressType}, {Type: uint256Type}, {Type: stringsType}, {Type: stringsType}, {Type: bytesType},
	}.Unpack(extraData)
	require.NoError(t, err)
	clientDataSetID := decoded[1].(*big.Int)
	require.Empty(t, decoded[2].([]string))
	sig := append([]byte{}, decoded[4].([]byte)...)
	require.Len(t, sig, 65)
	sig[64] -= 27 // contract form uses V of 27/28; recovery wants 0/1

	hash, err := eip712.GetMessageHash(eip712.GetDomain(chainID, serviceAddr), "CreateDataSet", map[string]interface{}{
		"clientDataSetId": clientDataSetID,
		"payee":           strings.ToLower(payee.Hex()),
		"metadata":        []map[string]interface{}{},
	})
	require.NoError(t, err)
	pub, err := crypto.SigToPub(hash, sig)
	require.NoError(t, err)
	return crypto.PubkeyToAddress(*pub)
}
