package simulated

import (
	"context"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
)

func TestScenarioReviewIndependentAlternatives(t *testing.T) {
	// Fixed, publicly known fixture key: never fund or reuse it on a real chain.
	key, err := crypto.HexToECDSA("0000000000000000000000000000000000000000000000000000000000000001")
	if err != nil {
		t.Fatal(err)
	}
	sender := crypto.PubkeyToAddress(key.PublicKey)
	okAddr := common.HexToAddress("0x1000000000000000000000000000000000000001")
	revertAddr := common.HexToAddress("0x1000000000000000000000000000000000000002")
	initial := big.NewInt(1_000_000_000_000_000_000)
	// Create a fresh allocation and backend for every alternative. Rollback only
	// removes pending transactions; it is not an undo for committed blocks.
	for _, scenario := range []struct {
		name string
		target common.Address
		want uint64
	}{
		{"stop", okAddr, types.ReceiptStatusSuccessful},
		{"revert", revertAddr, types.ReceiptStatusFailed},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			sim := NewBackend(types.GenesisAlloc{
				sender: {Balance: new(big.Int).Set(initial)},
				okAddr: {Balance: big.NewInt(0), Code: []byte{0x00}},
				revertAddr: {Balance: big.NewInt(0), Code: []byte{0x60,0x00,0x60,0x00,0xfd}},
			})
			t.Cleanup(func() {
				if err := sim.Close(); err != nil { t.Error(err) }
			})
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			client := sim.Client()
			before, err := client.BalanceAt(ctx, sender, nil)
			if err != nil { t.Fatal(err) }
			if before.Cmp(initial) != 0 { t.Fatal("scenario did not start from baseline") }
			chainID, err := client.ChainID(ctx)
			if err != nil { t.Fatal(err) }
			tx, err := types.SignTx(types.NewTx(&types.LegacyTx{
				Nonce: 0, To: &scenario.target, Gas: 100000,
				GasPrice: big.NewInt(10_000_000_000), Value: big.NewInt(7),
			}), types.LatestSignerForChainID(chainID), key)
			if err != nil { t.Fatal(err) }
			if err := client.SendTransaction(ctx, tx); err != nil { t.Fatal(err) }
			hash := sim.Commit()
			receipt, err := client.TransactionReceipt(ctx, tx.Hash())
			if err != nil { t.Fatal(err) }
			if receipt.Status != scenario.want || receipt.BlockHash != hash {
				t.Fatalf("unexpected receipt status or block: %+v", receipt)
			}
			balance, err := client.BalanceAt(ctx, scenario.target, receipt.BlockNumber)
			if err != nil { t.Fatal(err) }
			wantBalance := int64(0)
			if scenario.want == types.ReceiptStatusSuccessful { wantBalance = 7 }
			if balance.Cmp(big.NewInt(wantBalance)) != 0 {
				t.Fatalf("target balance=%s, want=%d", balance, wantBalance)
			}
			t.Logf("local scenario=%s status=%d block=%s target_balance=%s", scenario.name, receipt.Status, receipt.BlockHash, balance)
		})
	}
}
