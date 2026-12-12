package genesis

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

func TestFixedSystemAddresses(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("../contracts", addressSourcePath))
	if err != nil {
		t.Fatal(err)
	}
	if hash := crypto.Keccak256Hash(src); hash != addressSourceHash {
		t.Fatalf("compiled address source hash = %s, want %s", hash, addressSourceHash)
	}
	var profile map[string]common.Address
	if err := json.Unmarshal(development.SystemAddresses, &profile); err != nil {
		t.Fatal(err)
	}
	solidity := make(map[string]common.Address)
	declaration := regexp.MustCompile(`(?m)^address constant ([A-Z0-9_]+) = (0x[0-9a-fA-F]{40});$`)
	for _, match := range declaration.FindAllSubmatch(src, -1) {
		name := strings.ReplaceAll(string(match[1]), "_", "")
		solidity[name] = common.HexToAddress(string(match[2]))
	}
	goBindings := reflect.ValueOf(systemAddresses)
	if len(profile) != goBindings.NumField() || len(solidity) != goBindings.NumField() {
		t.Fatal("system address counts differ across Go, Solidity and the public profile")
	}
	seen := make(map[common.Address]string)
	for i := range goBindings.NumField() {
		name := goBindings.Type().Field(i).Name
		address := goBindings.Field(i).Interface().(common.Address)
		if prior, ok := seen[address]; ok {
			t.Errorf("%s and %s share system address %s", prior, name, address)
		}
		seen[address] = name
		if address == (common.Address{}) || address != profile[name] || address != solidity[strings.ToUpper(name)] {
			t.Errorf("%s differs across Go, Solidity and the public profile", name)
		}
	}
}
