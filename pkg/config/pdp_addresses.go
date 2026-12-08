package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/ethereum/go-ethereum/common"
)

var (
	tomlTableHeader = regexp.MustCompile(`^\s*\[\s*([^\]\s]+)\s*\]`)
	tomlOwnerKey    = regexp.MustCompile(`^\s*owner_address\s*=`)
	tomlPayeeKey    = regexp.MustCompile(`^\s*payee_address\s*=`)
)

// SetPDPAddresses sets pdp.owner_address to owner and pdp.payee_address to
// payee in the TOML config file at path, and leaves every other line as it
// was. The file must already set pdp.owner_address in a [pdp] table, as piri
// init writes it. The file is replaced in one rename, so it never holds a
// partial write.
func SetPDPAddresses(path string, owner, payee common.Address) error {
	return rewritePDPAddresses(path, owner, payee, true)
}

// CheckPDPAddresses reports whether SetPDPAddresses(path, owner, payee) would
// succeed, without changing what the file says: it builds the rewrite, then
// replaces the file with its current content the way SetPDPAddresses would.
// That catches a config piri cannot rewrite, a read-only directory, and a
// file that cannot be renamed over, such as a bind-mounted single file.
func CheckPDPAddresses(path string, owner, payee common.Address) error {
	return rewritePDPAddresses(path, owner, payee, false)
}

func rewritePDPAddresses(path string, owner, payee common.Address, apply bool) error {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(resolved)
	if err != nil {
		return err
	}
	out, err := setPDPAddresses(data, owner, payee)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if !apply {
		out = data
	}
	return replaceFile(resolved, out, info.Mode().Perm())
}

// replaceFile writes data to a temporary file next to path and renames it
// over path.
func replaceFile(path string, data []byte, perm os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func setPDPAddresses(data []byte, owner, payee common.Address) ([]byte, error) {
	lines := strings.SplitAfter(string(data), "\n")
	ownerLine := fmt.Sprintf("owner_address = %q\n", owner.Hex())
	payeeLine := fmt.Sprintf("payee_address = %q\n", payee.Hex())

	table := ""
	ownerAt, payeeAt := -1, -1
	for i, line := range lines {
		if m := tomlTableHeader.FindStringSubmatch(line); m != nil {
			table = m[1]
			continue
		}
		if table != "pdp" {
			continue
		}
		switch {
		case tomlOwnerKey.MatchString(line):
			ownerAt = i
		case tomlPayeeKey.MatchString(line):
			payeeAt = i
		}
	}
	if ownerAt < 0 {
		return nil, errors.New("no owner_address in a [pdp] table")
	}
	lines[ownerAt] = ownerLine
	if payeeAt >= 0 {
		lines[payeeAt] = payeeLine
	} else {
		lines[ownerAt] = ownerLine + payeeLine
	}
	out := []byte(strings.Join(lines, ""))

	// Check the result says what was meant before it replaces the file.
	var parsed struct {
		PDP struct {
			OwnerAddress string `toml:"owner_address"`
			PayeeAddress string `toml:"payee_address"`
		} `toml:"pdp"`
	}
	if _, err := toml.NewDecoder(bytes.NewReader(out)).Decode(&parsed); err != nil {
		return nil, fmt.Errorf("rewritten config does not parse: %w", err)
	}
	if parsed.PDP.OwnerAddress != owner.Hex() || parsed.PDP.PayeeAddress != payee.Hex() {
		return nil, errors.New("rewritten config does not hold the new addresses")
	}
	return out, nil
}
