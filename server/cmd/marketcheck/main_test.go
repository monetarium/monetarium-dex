// This code is available on the terms of the project LICENSE.md file,
// also available online at https://blueoakcouncil.org/license/1.0.0.

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// conf is what a case changes in the testnet server's VAR/BTC markets.json.
type conf struct {
	lot, rateStep, varBond, btcBond uint64
	btcBondConfs                    int
}

// testnet is the testnet server's markets.json as it ran.
var testnet = conf{lot: 20_000_000_000, rateStep: 1, varBond: 1_000_000_000, btcBond: 30000, btcBondConfs: 1}

// noLimit is a BTC cap no cost exceeds, for cases about something else.
const noLimit = "btc=18446744073709551615"

func writeConf(t *testing.T, c conf) string {
	t.Helper()
	js := fmt.Sprintf(`{
  "markets": [{"base": "VAR_testnet", "quote": "BTC_testnet", "lotSize": %d,
    "parcelSize": 1, "rateStep": %d, "epochDuration": 6000}],
  "assets": {
    "VAR_testnet": {"bip44symbol": "var", "network": "testnet", "maxFeeRate": 10,
      "swapConf": 1, "bondAmt": %d, "bondConfs": 1},
    "BTC_testnet": {"bip44symbol": "btc", "network": "testnet", "maxFeeRate": 50,
      "swapConf": 1, "bondAmt": %d, "bondConfs": %d}
  }
}`, c.lot, c.rateStep, c.varBond, c.btcBond, c.btcBondConfs)
	path := filepath.Join(t.TempDir(), "markets.json")
	if err := os.WriteFile(path, []byte(js), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestMarketCheck(t *testing.T) {
	tests := []struct {
		name    string
		edit    func(*conf)
		caps    string
		want    string // a line or part of one the report must hold
		wantErr bool
	}{
		{"testnet as run", nil, "btc=50000",
			"var_btc: minRate 118, rateStep 1, lowest valid rate 118, one lot at it costs 23600 Sats (0.00023600 BTC)", false},
		{"DCRDEX sample rate step", func(c *conf) { c.rateStep = 100000 }, "btc=50000",
			"FAIL var_btc: minRate 118, rateStep 100000, lowest valid rate 100000, one lot at it costs 20000000 Sats (0.20000000 BTC), above the cap of 50000", true},
		{"no cap for the quote", func(c *conf) { c.rateStep = 100000 }, "",
			"FAIL var_btc: minRate 118, rateStep 100000, lowest valid rate 100000, one lot at it costs 20000000 Sats (0.20000000 BTC), and -maxlotcost sets no cap for btc", true},
		{"rounds up mid-step", func(c *conf) { c.rateStep = 100 }, "btc=50000", "lowest valid rate 200, one lot at it costs 40000 Sats", false},
		{"cap at the cost passes", func(c *conf) { c.rateStep = 59 }, "btc=23600", "lowest valid rate 118, one lot at it costs 23600 Sats", false},
		{"cap one under the cost fails", nil, "btc=23599", "FAIL var_btc", true},
		{"cap symbol in capitals", func(c *conf) { c.rateStep = 100000 }, "BTC=50000", "above the cap of 50000", true},
		{"cap on no market's quote", nil, noLimit + ",ltc=1", "FAIL -maxlotcost caps ltc, which no market quotes", true},
		{"cap on the base", nil, noLimit + ",var=1", "FAIL -maxlotcost caps var, which no market quotes", true},
		{"lot at the base minimum", func(c *conf) { c.lot = 9580 }, noLimit, "var_btc: minRate 246346556,", false},
		{"lot under the base minimum", func(c *conf) { c.lot = 9579 }, noLimit, "FAIL var_btc: lotSize 9579 is below the base asset's minimum lot 9580", true},
		{"no bond", func(c *conf) { c.btcBond = 0 }, noLimit, "btc: no bond (bondAmt 0, bondConfs 1;", false},
		{"bond with no confirmations set", func(c *conf) { c.btcBondConfs = 0 }, noLimit, "btc: no bond (bondAmt 30000, bondConfs 0;", false},
		{"BTC bond at the minimum", func(c *conf) { c.btcBond = 22350 }, noLimit, "btc: bondAmt 22350 >= minimum bond 22350 at maxFeeRate 50", false},
		{"BTC bond below the minimum", func(c *conf) { c.btcBond = 22349 }, noLimit, "FAIL btc: bondAmt 22349 is below the minimum bond 22350", true},
		{"VAR bond at the minimum", func(c *conf) { c.varBond = 8590 }, noLimit, "var: bondAmt 8590 >= minimum bond 8590 at maxFeeRate 10", false},
		{"VAR bond below the minimum", func(c *conf) { c.varBond = 8589 }, noLimit, "FAIL var: bondAmt 8589 is below the minimum bond 8590", true},
		{"rate step that wraps the rounding", func(c *conf) { c.rateStep = 1<<64 - 1 }, noLimit, "FAIL var_btc: rateStep 18446744073709551615", true},
		{"rate past int64 on a small lot", func(c *conf) { c.lot, c.rateStep = 100_000_000, 1<<63 }, noLimit, "FAIL var_btc: rateStep 9223372036854775808", true},
		{"lot past int64", func(c *conf) { c.lot = 1 << 63 }, noLimit, "FAIL var_btc: rateStep 1 with lotSize 9223372036854775808", true},
		// rate × lot / 1e8 fits in 64 bits up to a rate of 2^64 / 200 at this lot.
		{"largest cost that fits", func(c *conf) { c.rateStep = 92233720368547758 }, noLimit, "one lot at it costs 18446744073709551600 Sats", false},
		{"smallest cost that does not", func(c *conf) { c.rateStep = 92233720368547759 }, noLimit, "FAIL var_btc: rateStep 92233720368547759", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := testnet
			if tt.edit != nil {
				tt.edit(&c)
			}
			var out strings.Builder
			err := run([]string{"-testnet", "-path", writeConf(t, c), "-maxlotcost", tt.caps}, &out)
			if (err != nil) != tt.wantErr {
				t.Fatalf("error %v, want error %v; report:\n%s", err, tt.wantErr, out.String())
			}
			if !strings.Contains(out.String(), tt.want) {
				t.Fatalf("report lacks %q:\n%s", tt.want, out.String())
			}
		})
	}
}

// TestMarketCheckWrongNetwork runs the testnet file as mainnet and as simnet
// with no caps, where an empty report would otherwise pass.
func TestMarketCheckWrongNetwork(t *testing.T) {
	for _, net := range []string{"mainnet", "simnet"} {
		args := []string{"-path", writeConf(t, testnet)}
		if net == "simnet" {
			args = append(args, "-simnet")
		}
		var out strings.Builder
		err := run(args, &out)
		if err == nil || !strings.Contains(err.Error(), "has no "+net+" markets") {
			t.Fatalf("a testnet file checked as %s gave error %v; report:\n%s", net, err, out.String())
		}
	}
}

func TestParseCapsRefuses(t *testing.T) {
	for _, s := range []string{"nosuch=1", "btc", "btc=x", "btc=-1", "btc=1,btc=2"} {
		if _, err := parseCaps(s); err == nil {
			t.Errorf("parseCaps(%q) took it", s)
		}
	}
}
