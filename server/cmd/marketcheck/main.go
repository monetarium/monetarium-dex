// This code is available on the terms of the project LICENSE.md file,
// also available online at https://blueoakcouncil.org/license/1.0.0.

// marketcheck reads a server markets.json and reports, per market, the lowest
// rate an order may carry and what one lot costs at that rate, and per asset its
// bond against the asset's minimum bond. Unlike validatemarkets it needs no fiat
// rates, which VAR does not have.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"math/bits"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"decred.org/dcrdex/dex"
	"decred.org/dcrdex/dex/calc"
	"decred.org/dcrdex/server/asset"
	_ "decred.org/dcrdex/server/asset/importall"
	dexsrv "decred.org/dcrdex/server/dex"
	"github.com/decred/dcrd/dcrutil/v4"
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string, w io.Writer) error {
	fs := flag.NewFlagSet("marketcheck", flag.ContinueOnError)
	path := fs.String("path", filepath.Join(dcrutil.AppDataDir("dcrdex", false), "markets.json"), "path to the markets.json file")
	testnet := fs.Bool("testnet", false, "check the testnet markets")
	simnet := fs.Bool("simnet", false, "check the simnet markets")
	capsArg := fs.String("maxlotcost", "", "highest cost of the cheapest lot per quote asset, in its atoms, e.g. btc=50000,ltc=2000000; every market's quote needs one")
	if err := fs.Parse(args); err != nil {
		return err
	}
	net := dex.Mainnet
	switch {
	case *testnet && *simnet:
		return errors.New("can't select testnet and simnet together")
	case *testnet:
		net = dex.Testnet
	case *simnet:
		net = dex.Simnet
	}
	caps, err := parseCaps(*capsArg)
	if err != nil {
		return err
	}
	markets, assets, err := dexsrv.LoadConfig(net, *path)
	if err != nil {
		return fmt.Errorf("error loading %q: %w", *path, err)
	}
	if len(markets) == 0 {
		// A file of another network loads no markets, and an empty report would pass.
		return fmt.Errorf("%q has no %s markets: check -testnet and -simnet", *path, net)
	}
	return check(markets, assets, caps, w)
}

// parseCaps reads "sym=atoms,sym=atoms" into a map keyed by asset ID.
func parseCaps(s string) (map[uint32]uint64, error) {
	caps := make(map[uint32]uint64)
	if s == "" {
		return caps, nil
	}
	for _, kv := range strings.Split(s, ",") {
		sym, v, ok := strings.Cut(kv, "=")
		id, known := dex.BipSymbolID(strings.ToLower(sym))
		if !ok || !known {
			return nil, fmt.Errorf("bad -maxlotcost entry %q: want a known symbol=atoms", kv)
		}
		if _, dup := caps[id]; dup {
			return nil, fmt.Errorf("-maxlotcost sets %s twice", sym)
		}
		atoms, err := strconv.ParseUint(v, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("bad -maxlotcost amount in %q: %w", kv, err)
		}
		caps[id] = atoms
	}
	return caps, nil
}

// check writes the report and returns an error naming the number of problems:
// a bond below its asset's minimum, a lot below its base asset's minimum, a
// cheapest lot above its quote's cap or with no cap, or a cap that no market's
// quote takes.
func check(markets []*dex.MarketInfo, assets []*dexsrv.Asset, caps map[uint32]uint64, w io.Writer) error {
	maxFeeRates := make(map[uint32]uint64, len(assets))
	var fails int
	for _, a := range assets {
		id, _ := dex.BipSymbolID(strings.ToLower(a.Symbol)) // LoadConfig refused unknown symbols
		maxFeeRates[id] = a.MaxFeeRate
		_, minBond, found := asset.Minimums(id, a.MaxFeeRate)
		if !found {
			return fmt.Errorf("no asset registered for %s", a.Symbol)
		}
		switch {
		case a.BondAmt == 0 || a.BondConfs == 0: // the server takes no bond in the asset then
			fmt.Fprintf(w, "%s: no bond (bondAmt %d, bondConfs %d; minimum %d at maxFeeRate %d)\n", a.Symbol, a.BondAmt, a.BondConfs, minBond, a.MaxFeeRate)
		case a.BondAmt < minBond:
			fails++
			fmt.Fprintf(w, "FAIL %s: bondAmt %d is below the minimum bond %d at maxFeeRate %d\n", a.Symbol, a.BondAmt, minBond, a.MaxFeeRate)
		default:
			fmt.Fprintf(w, "%s: bondAmt %d >= minimum bond %d at maxFeeRate %d\n", a.Symbol, a.BondAmt, minBond, a.MaxFeeRate)
		}
	}
	quoted := make(map[uint32]bool, len(markets))
	for _, m := range markets {
		quoted[m.Quote] = true
		// As validatemarkets checks it, without the fiat conversion VAR has no rate for.
		if minLot, _, _ := asset.Minimums(m.Base, maxFeeRates[m.Base]); m.LotSize < minLot {
			fails++
			fmt.Fprintf(w, "FAIL %s: lotSize %d is below the base asset's minimum lot %d\n", m.Name, m.LotSize, minLot)
		}
		// As the server sets each market's minimum rate in dex.NewDEX.
		quoteDust, _, _ := asset.Minimums(m.Quote, maxFeeRates[m.Quote])
		minRate := calc.MinimumMarketRate(m.LotSize, quoteDust)
		// The order router also refuses a rate that is not a multiple of the rate step.
		lowest := (minRate + m.RateStep - 1) / m.RateStep * m.RateStep
		// BaseToQuote wraps past these bounds, which would show a huge lot as cheap.
		if hi, _ := bits.Mul64(lowest, m.LotSize); lowest < minRate || lowest > math.MaxInt64 ||
			m.LotSize > math.MaxInt64 || hi >= calc.RateEncodingFactor {
			fails++
			fmt.Fprintf(w, "FAIL %s: rateStep %d with lotSize %d put the lowest rate or one lot's cost outside the 64-bit range BaseToQuote takes\n", m.Name, m.RateStep, m.LotSize)
			continue
		}
		cost := calc.BaseToQuote(lowest, m.LotSize)
		ui, err := asset.UnitInfo(m.Quote)
		if err != nil {
			return err
		}
		line := fmt.Sprintf("%s: minRate %d, rateStep %d, lowest valid rate %d, one lot at it costs %d %s (%s %s)",
			m.Name, minRate, m.RateStep, lowest, cost, ui.AtomicUnit, ui.ConventionalString(cost), ui.Conventional.Unit)
		// A market with no cap fails: a run without one would pass rateStep 100000.
		switch c, capped := caps[m.Quote]; {
		case !capped:
			fails++
			fmt.Fprintf(w, "FAIL %s, and -maxlotcost sets no cap for %s\n", line, dex.BipIDSymbol(m.Quote))
			continue
		case cost > c:
			fails++
			fmt.Fprintf(w, "FAIL %s, above the cap of %d\n", line, c)
			continue
		}
		fmt.Fprintln(w, line)
	}
	for id := range caps {
		if !quoted[id] {
			fails++
			fmt.Fprintf(w, "FAIL -maxlotcost caps %s, which no market quotes\n", dex.BipIDSymbol(id))
		}
	}
	if fails > 0 {
		return fmt.Errorf("%d market or asset settings need fixing", fails)
	}
	return nil
}
