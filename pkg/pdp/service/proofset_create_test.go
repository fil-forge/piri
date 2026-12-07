package service

import (
	"context"
	"crypto/ecdsa"
	"encoding/hex"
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
	signertypes "github.com/fil-forge/piri-signing-service/pkg/types"
	"github.com/fil-forge/ucantone/ucan"
	"github.com/fil-forge/ucantone/ucan/invocation"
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

// Fixed inputs for the create tests. ECDSA signing is deterministic, so a fixed
// payer key gives fixed calldata.
var (
	createTestChainID = big.NewInt(31337)
	createTestService = common.HexToAddress("0x00000000000000000000000000000000000000a1")
	createTestOwner   = common.HexToAddress("0x00000000000000000000000000000000000000aa")
	createTestPayee   = common.HexToAddress("0x00000000000000000000000000000000000000bb")
	createTestNonce   = big.NewInt(42)
)

func createTestPayerKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := crypto.HexToECDSA("4c0883a69102937d6231471b5dbb6204fe5129617082792ae468d01a3f362318") // test only
	require.NoError(t, err)
	return key
}

// newCreateTestService returns a PDPService that can build createDataSet
// calldata. It has no sender or database, so a test that reaches the send
// step panics.
func newCreateTestService(t *testing.T, signing signertypes.SigningService, termsID *common.Hash) *PDPService {
	t.Helper()
	return &PDPService{
		cfg: appconfig.PDPServiceConfig{
			OwnerAddress:   createTestOwner,
			PayerAddress:   crypto.PubkeyToAddress(createTestPayerKey(t).PublicKey),
			ChainID:        createTestChainID,
			Contracts:      appconfig.ContractAddresses{Service: createTestService},
			StorageTermsID: termsID,
		},
		address:          createTestOwner,
		signingService:   signing,
		edc:              eip712.NewExtraDataEncoder(),
		verifierContract: abiVerifier{},
		registryContract: &mockRegistry{
			isRegistered: true,
			providerInfo: &smartcontracts.ProviderInfo{ID: big.NewInt(1), ServiceProvider: createTestOwner, Payee: createTestPayee},
		},
		serviceContract: &mockServiceContract{approved: true},
	}
}

func createTestSigner(t *testing.T) signertypes.SigningService {
	t.Helper()
	return inprocess.New(signingservice.NewSigner(createTestPayerKey(t), createTestChainID, createTestService))
}

// With no storage terms ID configured, the calldata is byte for byte what piri
// built before storage terms existed.
func TestCreateDataSetCallWithoutStorageTermsIsUnchanged(t *testing.T) {
	want :=
		"bbae41cb" +
			"00000000000000000000000000000000000000000000000000000000000000a1" +
			"0000000000000000000000000000000000000000000000000000000000000040" +
			"0000000000000000000000000000000000000000000000000000000000000160" +
			"0000000000000000000000002c7536e3605d9c16a7a3d7b1898e529396a65c23" +
			"000000000000000000000000000000000000000000000000000000000000002a" +
			"00000000000000000000000000000000000000000000000000000000000000a0" +
			"00000000000000000000000000000000000000000000000000000000000000c0" +
			"00000000000000000000000000000000000000000000000000000000000000e0" +
			"0000000000000000000000000000000000000000000000000000000000000000" +
			"0000000000000000000000000000000000000000000000000000000000000000" +
			"0000000000000000000000000000000000000000000000000000000000000041" +
			"8f1f50651f8b8def743dc52c738ab78b4408ff8a43fafd13a98b2dcf1d77e254" +
			"32da45f99f7e59a6dd853b7f6e0b8add61401c3cb11a564ff406bec3821dcaeb" +
			"1c00000000000000000000000000000000000000000000000000000000000000"

	data, err := newCreateTestService(t, createTestSigner(t), nil).createDataSetCall(t.Context(), createTestNonce)
	require.NoError(t, err)
	require.Equal(t, want, hex.EncodeToString(data))
}

func TestCreateDataSetCallWithStorageTerms(t *testing.T) {
	for name, termsID := range map[string]common.Hash{
		"leading zero byte": common.HexToHash("0x00a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718293a4b5c6d7e8f"),
		"all zero":          {},
	} {
		t.Run(name, func(t *testing.T) {
			svc := newCreateTestService(t, createTestSigner(t), &termsID)
			data, err := svc.createDataSetCall(t.Context(), createTestNonce)
			require.NoError(t, err)

			extraData := createDataSetExtraData(t, data)
			word := func(i int) []byte { return extraData[32*i : 32*(i+1)] }
			// FWSS reads the keys offset in word 2: 192 selects the
			// six-field storage terms payload, and word 5 is the terms ID.
			require.Equal(t, common.BigToHash(big.NewInt(192)).Bytes(), word(2))
			require.Equal(t, termsID.Bytes(), word(5))

			decoded := unpackStorageTermsExtraData(t, extraData)
			require.Equal(t, [32]byte(termsID), decoded[5].([32]byte))
			digest, err := eip712.GetCreateDataSetWithStorageTermsHash(
				eip712.GetDomain(createTestChainID, createTestService),
				decoded[1].(*big.Int), createTestPayee, nil, termsID)
			require.NoError(t, err)
			require.Equal(t, crypto.PubkeyToAddress(createTestPayerKey(t).PublicKey),
				recoverSigner(t, digest, decoded[4].([]byte)))
		})
	}
}

// legacyOnlySigner answers a storage terms request the way a signing service
// built before storage terms does: it drops the terms ID and signs
// CreateDataSet.
type legacyOnlySigner struct {
	signertypes.SigningService
}

func (s legacyOnlySigner) SignCreateDataSetWithStorageTerms(
	ctx context.Context,
	issuer ucan.Issuer,
	dataSet *big.Int,
	payee common.Address,
	metadata []eip712.MetadataEntry,
	_ [32]byte,
	proofs []ucan.Delegation,
	options ...invocation.Option,
) (*eip712.AuthSignature, error) {
	return s.SignCreateDataSet(ctx, issuer, dataSet, payee, metadata, proofs, options...)
}

func TestCreateProofSetRefusesALegacySignatureForStorageTerms(t *testing.T) {
	termsID := common.HexToHash("0x01")
	svc := newCreateTestService(t, legacyOnlySigner{createTestSigner(t)}, &termsID)

	// The service has no sender, so reaching the send step would panic.
	_, err := svc.CreateProofSet(t.Context())
	require.ErrorContains(t, err, "the signing service predates storage terms")
}

// createDataSetExtraData unpacks createDataSet calldata and returns its
// extraData.
func createDataSetExtraData(t *testing.T, data []byte) []byte {
	t.Helper()
	verifierABI, err := bindings.PDPVerifierMetaData.GetAbi()
	require.NoError(t, err)
	method := verifierABI.Methods["createDataSet"]
	require.Equal(t, method.ID, data[:4])
	args, err := method.Inputs.Unpack(data[4:])
	require.NoError(t, err)
	require.Equal(t, createTestService, args[0].(common.Address))
	return args[1].([]byte)
}

// unpackStorageTermsExtraData decodes the six-field storage terms create
// payload.
func unpackStorageTermsExtraData(t *testing.T, extraData []byte) []interface{} {
	t.Helper()
	var args abi.Arguments
	for _, typ := range []string{"address", "uint256", "string[]", "string[]", "bytes", "bytes32"} {
		abiType, err := abi.NewType(typ, "", nil)
		require.NoError(t, err)
		args = append(args, abi.Argument{Type: abiType})
	}
	decoded, err := args.Unpack(extraData)
	require.NoError(t, err)
	return decoded
}

// recoverSigner recovers the address that signed digest. The signature carries
// the contract's V of 27 or 28.
func recoverSigner(t *testing.T, digest, signature []byte) common.Address {
	t.Helper()
	sig := append([]byte{}, signature...)
	require.Len(t, sig, 65)
	sig[64] -= 27
	pub, err := crypto.SigToPub(digest, sig)
	require.NoError(t, err)
	return crypto.PubkeyToAddress(*pub)
}
