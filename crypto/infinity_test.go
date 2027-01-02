package crypto

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
)

// Una firma con r = x(G) y s = e recupera el punto en el infinito.
func firmaInfinito(t *testing.T) ([]byte, []byte) {
	t.Helper()
	hash := Keccak256([]byte("infinito"))
	e := new(big.Int).SetBytes(hash)
	e.Mod(e, S256().Params().N)
	sig := make([]byte, 65)
	S256().Params().Gx.FillBytes(sig[0:32])
	e.FillBytes(sig[32:64])
	sig[64] = 0
	return hash, sig
}

var dirCero = common.HexToAddress("0x3f17f1962B36e491b30A40b2405849e597Ba5FB5")

func TestSigToPubInfinito(t *testing.T) {
	hash, sig := firmaInfinito(t)
	pub, err := SigToPub(hash, sig)
	if err != nil {
		t.Fatalf("SigToPub devolvio error: %v", err)
	}
	if dir := PubkeyToAddress(*pub); dir != dirCero {
		t.Fatalf("direccion incorrecta: %s", dir.Hex())
	}
}

func TestEcrecoverInfinito(t *testing.T) {
	hash, sig := firmaInfinito(t)
	pub, err := Ecrecover(hash, sig)
	if err != nil {
		t.Fatalf("Ecrecover devolvio error: %v", err)
	}
	if len(pub) != 65 || pub[0] != 4 {
		t.Fatalf("formato incorrecto: len=%d prefijo=%d", len(pub), pub[0])
	}
	for i := 1; i < 65; i++ {
		if pub[i] != 0 {
			t.Fatalf("byte %d no es cero", i)
		}
	}
	if dir := common.BytesToAddress(Keccak256(pub[1:])[12:]); dir != dirCero {
		t.Fatalf("direccion derivada incorrecta: %s", dir.Hex())
	}
}
