package service

import (
	"bytes"
	"errors"
	"io"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/fil-forge/libforge/testutil"
	commcid "github.com/filecoin-project/go-fil-commcid"
	commp "github.com/filecoin-project/go-fil-commp-hashhash"
	"github.com/ipfs/go-cid"
	"github.com/multiformats/go-multicodec"
	mh "github.com/multiformats/go-multihash"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

func TestDoCommp(t *testing.T) {
	size := uint64(10 * 1024)
	t.Run("Sha2_256Trunc254Padded", func(t *testing.T) {
		data := testutil.RandomBytes(t, int(size))
		c := &commp.Calc{}

		n, err := io.Copy(c, bytes.NewReader(data))
		require.NoError(t, err)
		require.EqualValues(t, size, n)

		commpDigest, paddedSize, err := c.Digest()
		require.NoError(t, err)

		v2cid, err := commcid.DataCommitmentToPieceCidv2(commpDigest, size)
		require.NoError(t, err)

		commpMh, err := mh.Encode(commpDigest, uint64(multicodec.Sha2_256Trunc254Padded))
		require.NoError(t, err)

		actualV2CID, actualPaddedSize, _, err := doCommp(commpMh, bytes.NewReader(data), size)
		require.NoError(t, err)

		require.Equal(t, paddedSize, actualPaddedSize)
		require.Equal(t, v2cid.String(), actualV2CID.String())

	})
	t.Run("Fr32Sha256Trunc254Padbintree", func(t *testing.T) {
		data := testutil.RandomBytes(t, int(size))
		c := &commp.Calc{}

		n, err := io.Copy(c, bytes.NewReader(data))
		require.NoError(t, err)
		require.EqualValues(t, size, n)

		commpDigest, paddedSize, err := c.Digest()
		require.NoError(t, err)

		v2cid, err := commcid.DataCommitmentToPieceCidv2(commpDigest, size)
		require.NoError(t, err)

		commpMh, err := mh.Encode(commpDigest, uint64(multicodec.Fr32Sha256Trunc254Padbintree))
		require.NoError(t, err)

		actualV2CID, actualPaddedSize, _, err := doCommp(commpMh, bytes.NewReader(data), size)
		require.NoError(t, err)

		require.Equal(t, paddedSize, actualPaddedSize)
		require.Equal(t, v2cid.String(), actualV2CID.String())
	})
	t.Run("user-specified cid", func(t *testing.T) {
		data := testutil.RandomBytes(t, int(size))

		c := &commp.Calc{}
		n, err := io.Copy(c, bytes.NewReader(data))
		require.NoError(t, err)
		require.EqualValues(t, size, n)

		commpDigest, paddedSize, err := c.Digest()
		require.NoError(t, err)

		v2cid, err := commcid.DataCommitmentToPieceCidv2(commpDigest, size)
		require.NoError(t, err)

		userCID := randomCID(t, data)
		actualV2CID, actualPaddedSize, _, err := doCommp(userCID.Hash(), bytes.NewReader(data), size)
		require.NoError(t, err)

		require.Equal(t, paddedSize, actualPaddedSize)
		require.Equal(t, v2cid.String(), actualV2CID.String())
	})
}

func TestDoCommpStopsWorkersOnReadError(t *testing.T) {
	// Enough data to start the layer workers before the read fails.
	data := testutil.RandomBytes(t, 1<<20)
	reader := io.MultiReader(bytes.NewReader(data), errReader{errors.New("read failed")})
	blob := randomMultihash(t, data)

	_, _, _, err := doCommp(blob, reader, uint64(2*len(data)))
	require.ErrorContains(t, err, "read failed")

	require.Eventually(t, func() bool { return commpGoroutines() == 0 }, 5*time.Second, 10*time.Millisecond,
		"commp layer workers still running after a failed read")
}

type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

// commpGoroutines counts running goroutines started by the commp calculator.
func commpGoroutines() int {
	buf := make([]byte, 1<<20)
	buf = buf[:runtime.Stack(buf, true)]
	n := 0
	for _, g := range strings.Split(string(buf), "\n\n") {
		if strings.Contains(g, "go-fil-commp-hashhash.(*Calc).addLayer") {
			n++
		}
	}
	return n
}

func randomCID(t *testing.T, data []byte) cid.Cid {
	return cid.NewCidV1(cid.Raw, randomMultihash(t, data))
}

func randomMultihash(t *testing.T, data []byte) mh.Multihash {
	return lo.Must(mh.Sum(data, mh.SHA2_256, -1))
}
