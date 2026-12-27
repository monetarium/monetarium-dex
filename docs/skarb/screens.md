# Skarb stage: trading screens

The screens over what [`plan.md`](plan.md) steps 3-7 build, desktop only. One server, VARDEX, so
there is no server choice. Out of this plan: charts, Cryptopower's "Centralized Exchange" tab, and
mobile (plan.md step 6 builds no DEX code into it).

Each step below is one screen or one group of screens in `skarb-wallet`, and ends when its named
tests pass and its named check is done. Every step needs step 1 and plan.md step 5, which brings DEX
core into Skarb; a step needs no other unless its **Needs** line or a plan.md step it cites says so.
Tests run on Gio-free functions; a step that moves coins also has a test against this repository's
VAR, BTC, LTC and `dcrdex` simnet harnesses, as plan.md step 5's do. Each new user-facing text is a
key in `en.go` and `uk.go`, the locales Skarb shows
([`ui/values/strings_test.go:10-18`][skarb:ui/values/strings_test.go:10-18]);
**`TestTradingStringsLocalized`** checks that every key the trading screens use is in both.

Versions read, each citation linking to the file at that commit:

- DEX = this repository, `main` at `c5ba192e`; steps 6 and 7 at `fdc27ee7`
- SKARB = `skarb-wallet` `97cac0ab` (main); `libwallet/trading_matches_dex.go` at
  `852b339a`; what steps 1-5 built, read at `a42ec1ec`
- CP = Cryptopower `8c4ca8b6` (master), whose DEX screens (`ui/page/dcrdex`) Skarb removed; the
  basis for the screens below. Bison's web screens (DEX `client/webserver`) are a second reference.

Amounts stay in atoms from the text the user types to the call into core: VAR, BTC and LTC have 8
decimals, a decimal string is parsed into atoms without `float64`, and a rate is a message rate
rounded down to the market's rate step. CP converts through `float64`
(CP [`ui/page/dcrdex/market.go:1732-1756`][cp:ui/page/dcrdex/market.go:1732-1756]).

The market screens take the base coin from the market, not a fixed VAR: the lot size, the volume
and the quantities, so a market with another base coin, such as BTC/LTC, needs no Skarb change.
Bond and lock-time figures in the texts come from the network's parameters (plan.md step 5); this
plan quotes mainnet's.

## Where the screens sit

Skarb's sidebar has Overview, then the wallet list; a selected wallet expands into its tabs (SKARB
[`ui/page/root/home_page.go:534-614`][skarb:ui/page/root/home_page.go:534-614],
[`ui/page/wallet/single_wallet_main_page.go:85-108`][skarb:ui/page/wallet/single_wallet_main_page.go:85-108]).
Once trading is on and no turn-on started this session is under way (step 1), the sidebar gets a
"Trading" group between Overview and the wallet list: Markets (the market stats, the order book and
the order form, steps 4-6), Orders (step 7), BTC, LTC (step 3, a page for each coin core holds a
wallet of; both, each with a line saying why in place of its content, when trading is on but core
does not run this session) and Bond (step 2). Before that, and with trading off, the group is
absent.

## Step 1. Turning trading on, the Trading group and the badge

- **Turn-on.** A wallet's Settings tab gets a Trading section with "Trade with this wallet". Its
  dialog shows plan.md step 5's user-facing text (one install at a time, a lost DEX database, after
  a restore, a bond not yet stored by the server or one with less than ~30 days left until its
  refund date when trading is turned on, keeping the computer on, the first BTC and LTC sync) before
  the user confirms, and plan.md step 5's refusals show in a dialog of their own: a wallet with no
  stored mnemonic or a watch-only one; core already initialized from another wallet's seed (plan.md
  step 5), found only after the passphrases: "Trading is already set up on this computer.", with
  "Reset trading data"; that reset runs only after core's `Login` returns without error, a failed
  one refusing it with the error, then runs the checks below; during turn-on progress the wait line
  (below) shows in its place, before any passphrase or login; a network with no VARDEX server:
  "Trading is not available on [network].", and there is no Trading group (plan.md step 5). With no
  startup passphrase set, the dialog says one is required and opens app settings' startup
  passphrase, as plan.md step 5 requires; a startup PIN is refused.
- **Progress.** After the confirm, until `Login` has returned, the VAR wallet and the native wallets
  of the coins the server lists are created and synced and discovery has returned (plan.md step 7),
  the wallet's Trading section shows the stage in place of "Reset trading data": logging in to
  VARDEX, the sync progress of the VAR, BTC and LTC wallets, then "Restoring VARDEX account"
  (plan.md step 7's account discovery: the VARDEX account, not a wallet's Account). The Trading
  group appears once it is done. Trading is on from when core's VAR wallet is created, not from
  `InitializeClient`, and a turn-on cut short after that resumes at the next start from the stage
  reached, in the background: the Trading group shows at once, and no progress; one cut short before
  it resumes at the next turn-on (plan.md step 5).
- **Badge.** A "Trading" badge next to the trading wallet's name in its sidebar entry (SKARB
  [`ui/page/root/home_page.go:692-699`][skarb:ui/page/root/home_page.go:692-699]) and next to the
  wallet selector in the top bar
  ([`ui/page/wallet/single_wallet_main_page.go:816`][skarb:ui/page/wallet/single_wallet_main_page.go:816]).
  One wallet at most carries it.
- **Reset and switch.** The trading wallet's Trading section has "Reset trading data" (plan.md step
  5's reset); another wallet's has "Trade with this wallet instead" (plan.md step 5's switch).
  Removing the trading wallet uses Skarb's own dialog
  ([`ui/page/wallet/wallet_settings_page.go:503-616`][skarb:ui/page/wallet/wallet_settings_page.go:503-616]).
  Each asks for the startup passphrase, then shows plan.md step 5's refusal as one list, a line per
  blocker with its way out and the screen that holds it: an active match, wait for it to finish
  (Orders); an open order, cancel it if it is booked (Orders); the bonds, in one line, turn renewal
  off and the last one's refund date and, with trading on and no server config since Skarb started,
  disable the account (Bond); renewal on with no bond held, turn it off (Bond); a BTC or LTC
  balance, send it out (that coin's page); an active order one of whose wallets did not open; with
  trading off, a BTC or LTC wallet not synced. From turn-on until its progress is done, removing,
  resetting and switching are refused with "Wait for turning trading on to finish."; when a start
  finishes the turn-on, or a BTC or LTC wallet has not synced, with "Wait for the trading wallets to
  finish syncing." (plan.md step 5). A turn-on also refuses, with the first line, a VAR wallet's
  spending passphrase change and a first bond. Without a blocker, each asks to confirm with "This
  deletes this computer's trading data: order history and the BTC and LTC wallets' history.", then
  goes ahead; for each coin with a remainder too small to send, the confirm also has "[amount]
  [coin] remains and is too small to send. Only the trading wallet's seed, in Skarb, recovers it.",
  and for a BTC or LTC wallet that did not open a line that its balance could not be read. A
  confirmed reset turns trading off: the Trading group and the badge go. A switch checks the new
  wallet's turn-on refusals (no stored mnemonic, watch-only) first, then the blockers, then asks to
  confirm; only then does it reset and open the new wallet's turn-on dialog.

**Tests:**

- **`TestBlockerLines`.** Given a refusal for an active match, two bonds and a BTC balance, there is
  one line each for the match, the bonds, with the later refund date, and the balance, naming its
  way out and its screen. With none, the confirm has only the trading-data line; with a BTC
  remainder too small to send, it also has the dust line, naming that remainder in BTC. While a
  turn-on runs, the refusal is the wait line.
- **`TestTurnOnStage`.** A wallet's Trading section shows the turn-on while trading is off, the
  progress while its own turn-on runs, and with trading on the reset on the trading wallet and the
  switch on another; the Trading group shows with trading on and no turn-on started this session
  running.
- `TestTradingStringsLocalized`.

**Check**, by hand on the harnesses: turning trading on with a fresh wallet shows the progress
stages, then the Trading group; the badge is on that wallet only. Quitting during the BTC sync and
starting again finishes the turn-on. A reset removes the Trading group and the badge; a switch then
shows the new wallet's turn-on dialog.

## Step 2. Bond

**Needs** step 3 for a BTC or LTC bond.

- **Bond coin.** Each coin, among VAR and the coins of the server's markets, that the server sets a
  bond amount for, with that amount (`Exchange.BondAssets`,
  DEX [`client/core/types.go:710`][dex:client/core/types.go:710]; VARDEX's values are in plan.md,
  "Lot and bond") and the balance it needs: twice the amount plus core's fee buffer, since core
  holds back funds for the renewal bond (`BondsFeeBuffer`,
  [`client/core/bond.go:1336-1340`][dex:client/core/bond.go:1336-1340], and
  [`:300-303`][dex:client/core/bond.go:300-303]). A VAR bond comes from the trading account, funded
  from its wallet by an ordinary transaction (plan.md step 5): "Send VAR to the trading account:
  Receive › [trading account]", whose account list includes it (SKARB
  [`ui/page/receive/receive_page.go:164-172`][skarb:ui/page/receive/receive_page.go:164-172]). For
  a BTC or LTC bond the screen names the amount to deposit and links to that coin's Receive.
- **First bond.** `PostBond` with the chosen coin and amount and the startup passphrase
  ([`client/core/bond.go:1369`][dex:client/core/bond.go:1369], the password check at
  [`:1399-1402`][dex:client/core/bond.go:1399-1402]); a first bond keeps its tier by default
  ([`:1424-1427`][dex:client/core/bond.go:1424-1427]), which is renewal on. While a turn-on, or a
  start finishing one, runs, it is refused with "Wait for turning trading on to finish." The screen
  then shows the bond's confirmations up to the count the server requires, as CP's last onboarding
  step did (CP
  [`ui/page/dcrdex/dex_onboarding_page.go:765`][cp:ui/page/dcrdex/dex_onboarding_page.go:765]).
  Changing the coin later is `UpdateBondOptions` with the new asset
  ([`client/core/bond.go:1137`][dex:client/core/bond.go:1137]): the next renewal posts in it, and
  posted bonds stay until they refund.
- **Status.** Bonded and effective tier; each live bond with its coin, amount, the server's expiry
  and its refund date (its lock time); each expired bond waiting for its refund, with that date.
- **Renewal.** plan.md step 5's control: on is target tier 1, set with the bond coin (after a
  restore that left renewal off, the found bond's, plan.md step 7); off is 0. Its text for off: no
  new bond is posted, and posted bonds refund after their lock times while Skarb runs logged in and
  core has the server's config.
- **Disable and enable account.** "Disable VARDEX account", plan.md step 5's second way out, sits
  here and asks for the startup passphrase (`ToggleAccountStatus`,
  [`client/core/account.go:51`][dex:client/core/account.go:51]). Once disabled, "Enable VARDEX
  account" takes its place and also asks for the startup passphrase (`ToggleAccountStatus` with
  disable false). While an order is active, disabling is refused: "The VARDEX account cannot be
  disabled while an order is active." Accepted limit: a failed enable leaves the account logged out
  until Skarb restarts.
- **Suspended.** The server takes the account's penalties off its bonded tier
  ([`server/account/account.go:187-189`][dex:server/account/account.go:187-189]) and refuses its
  orders below tier 1 ([`server/market/orderrouter.go:234`][dex:server/market/orderrouter.go:234],
  [`:343`][dex:server/market/orderrouter.go:343]); core refuses them first
  ([`client/core/core.go:5971-5972`][dex:client/core/core.go:5971-5972]). Matches already made go
  on. When the account has penalties and its effective tier is below 1, the Bond screen shows
  "VARDEX account suspended": the penalties, the score, the last penalty's broken rule and time, if
  its `Penalized` notification, which only a connected account gets, is among core's newest 500 (
  [`client/core/locale_ntfn.go:277-280`][dex:client/core/locale_ntfn.go:277-280]), and the way out,
  an extra bond for each penalty not covered yet, with its amount and the balance it needs, counted
  as for the first bond. With less available, the control does not submit and says to fund it first,
  as the Bond coin card does: core checks the balance only when the tier or the bond coin changes
  ([`client/core/bond.go:1263-1264`][dex:client/core/bond.go:1263-1264]), and a failed post is a log
  line only.
- **Extra bond.** The control sets core's penalty compensation (`UpdateBondOptions` with
  `PenaltyComps`, [`client/core/types.go:212-218`][dex:client/core/types.go:212-218]) to the
  account's current penalties; it does not post a one-off bond (`PostBond`). Why:
  - core's renewal posts enough bonds for the target tier, plus bonds to cover penalties up to
    `PenaltyComps` ([`client/core/bond.go:433-454`][dex:client/core/bond.go:433-454]). With
    `PenaltyComps` at 0, a one-off bond covers the penalty only until the renewal: the one-off bond
    takes the current bond's lock time when that one is far enough out
    ([`:1557-1585`][dex:client/core/bond.go:1557-1585]), and once both lapse core replaces only
    the target tier, so the account is suspended again while its renewed bond stays locked;
  - with `PenaltyComps` set, core posts the extra bond itself and renews it while the server reports
    the penalties. Once the server reports none, it posts no more, and the extra bonds refund at
    their lock times;
  - raising the target tier would also keep the account trading, but keeps the extra bond locked
    after the penalties clear.

  The setting stays: a later penalty, up to the count set, gets a bond posted with no prompt. The
  Bond screen shows it ("cover up to N penalties", N extra bonds at most) and lets the user set it
  back to 0. Core posts no bond at target tier 0
  ([`client/core/bond.go:646-648`][dex:client/core/bond.go:646-648]), so with renewal off the
  control also turns renewal on, and says so. The same call sets the most core may keep bonded
  (`MaxBondedAmt`) to the larger of core's own minimum for the tier and the count, 4 bonds for each
  ([`:1239`][dex:client/core/bond.go:1239]), and what the coin's own bonds hold, counting those
  whose key core found, plus one bond for each: core keeps its cap when only `PenaltyComps` rises (a
  lower one lowers the cap) ([`:1319-1322`][dex:client/core/bond.go:1319-1322]), and at renewal it
  posts no more than the cap allows ([`:670-676`][dex:client/core/bond.go:670-676]).

  **Run on the harnesses** on 2026-11-27, at DEX `c5ba192e`, before this step was built: three
  accounts at tier 1 with VAR bonds, each suspended by one failed match as maker on a `dcrdex`
  server started with `--penaltythreshold=4`. Core refused each one's orders. With `PenaltyComps` at
  0 it still renewed the bond, and the account stayed suspended but for the time between the new
  bond's confirmation and the old one's expiry, when it could trade. A one-off `PostBond` took the
  first bond's lock time and let the account trade until the renewal, after which it was suspended
  again. With `PenaltyComps` at 1, core posted the extra bond, again at the first bond's lock time,
  and at the renewal posted two bonds' worth, and the account traded throughout. The cap stayed at 4
  bonds, which that renewal needed exactly. Not run then: BTC and LTC bonds, two penalties, a second
  renewal, a penalty clearing.

**Tests:**

- **`TestBondChoices`.** For fixed bond assets and fee buffers, the choices show each amount and the
  balance each needs.
- **`TestSuspendedView`.** At a bonded tier of 1 with 1 penalty the suspended view shows, naming 1
  penalty and one bond's amount; with 0 penalties it does not.
- **`TestExtraBondForm`.** The control's form sets `PenaltyComps` to the penalties and
  `MaxBondedAmt` to 4 bonds for each of the tier and the penalties, for a coin with no bonds held,
  and sets the target tier to 1 only when it was 0; `TestBondCap` covers the rest of the cap.
- **`TestExtraBondKeepsTrading`**, against the harnesses, with the `dcrdex` server started with
  `--penaltythreshold=4` so that one failed match as maker (score -4) makes one penalty: an account
  at tier 1, suspended so, has an order placed through core refused; after the extra-bond control,
  an order placed through core succeeds; after the first bond's renewal, it still succeeds. Run
  three times, with a VAR, a BTC and an LTC bond, and once more with a VAR bond and two failed
  matches (two penalties), which the cap above stops without its raise.

**Check**, by hand on the harnesses: a first bond in each coin, its confirmations, then renewal off.
Disabling the account and enabling it again brings the order form back.

## Step 3. The BTC and LTC wallet pages

Over DCRDEX's native SPV wallets in core (plan.md step 5). Each page has:

- **Info:** the balance, split as core reports it: available (labelled "Spendable"), immature,
  locked in orders, in swap contracts, in bonds, reserved for bond renewal (`BondReserves`) (DEX
  [`client/core/types.go:106-118`][dex:client/core/types.go:106-118], `AssetBalance`
  [`client/core/core.go:7180`][dex:client/core/core.go:7180]), and the sync state.
- **Receive:** the wallet's current address, shown as Skarb's own Receive shows one; "Next address"
  gets a new one (`NewDepositAddress`, [`client/core/core.go:4019`][dex:client/core/core.go:4019]).
- **Send:** address, amount, an option to take the fee from the amount, the fee estimate
  (`EstimateSendTxFee`, [`:5562`][dex:client/core/core.go:5562]) and the startup passphrase
  (`Send`, [`:5396`][dex:client/core/core.go:5396]). plan.md step 5's refusal sends the user here.
- **Transactions:** `TxHistory` ([`:5846`][dex:client/core/core.go:5846]), newest first, paged.

**Tests:**

- **`TestCoinAmountParse`.** For 8 decimals, decimal text gives atoms exactly ("0.00000001" is 1,
  "21" is 2 100 000 000); a ninth decimal, a sign or an exponent is refused.
- **`TestCoinPageSend`**, against the harnesses, for BTC and for LTC: a deposit to the Receive
  address shows in Info; a send of all of it with the fee taken from the amount leaves no balance,
  and plan.md step 5's refusal for that coin's balance lifts.

## Step 4. Markets

- **Content.** The pairs the server lists (VAR/BTC, VAR/LTC); for the one picked, in coin amounts:
  price, 24h change, high, low and volume, from core's spot price (`msgjson.Spot`, DEX
  [`dex/msgjson/types.go:1288-1298`][dex:dex/msgjson/types.go:1288-1298]); "—" while the market has
  no trades and, but for the price, when the figures are over an hour old. With the server out of
  reach the page says "Cannot reach the server" and empties the book; before a first bond it works
  through the view-only connection plan.md step 7 stores.
- **24h change.** CP shows high minus low as the change and the fraction as the percent (CP
  [`ui/page/dcrdex/market.go:667-668`][cp:ui/page/dcrdex/market.go:667-668],
  [`:700`][cp:ui/page/dcrdex/market.go:700]), so a 5% rise reads 0.05%. `Change24` is the rise as a
  fraction of the rate 24 hours ago (DEX
  [`dex/candles/candles.go:177`][dex:dex/candles/candles.go:177]). Skarb shows the change
  as `Rate − Rate / (1 + Change24)`, rounded to the nearest atom of the quote coin, and the percent
  as `100 × Change24` to two decimals (Bison shows it to one,
  [`client/webserver/site/src/js/markets.ts:3619`][dex:client/webserver/site/src/js/markets.ts:3619]).
- **Volume.** In the base coin, `Vol24`; in the quote coin, `calc.BaseToQuote(Rate, Vol24)`
  ([`dex/calc/convert.go:24`][dex:dex/calc/convert.go:24]), the `Vol24 × Rate / 10⁸` Bison computes
  in floats
  ([`client/webserver/site/src/js/wallets.ts:1581`][dex:client/webserver/site/src/js/wallets.ts:1581]).
  CP divides by the rate instead (CP
  [`ui/page/dcrdex/market.go:671-672`][cp:ui/page/dcrdex/market.go:671-672]), a third fix.
- **USD value.** A small grey "≈ $…" under the price: the price in the quote coin times that coin's
  USD rate from Skarb's rate source (below). "≈ $—" while there is no price from the last hour or no
  rate, or the rate is older than 2 hours by its own fetch time. Under a cent the figure has two
  significant digits. With "Show USD value" off, or on testnet or simnet, nothing is drawn. Step 6
  shows a "≈ $…" of its own at "You give" only.
- **Skarb's rate source.** Skarb's own, `libwallet/rate_source.go` (SKARB
  [`:66-116`][skarb:libwallet/rate_source.go:66-116]), asks Coinpaprika only. `GetTicker` returns
  the last rate and makes no request. The loop makes one only on mainnet, with trading on (step 1)
  and "Show USD value" on: an hour after the last reply, or 5 minutes after a failed try. A user who
  never trades sends no rate request. Core keeps starting with no fiat rate sources (plan.md step
  5's second core fix): a second source would show other figures and make a request no switch stops.
  - A rate kept after a failed refresh shows for up to 2 hours.
  - Coinpaprika's tickers are matched by id, `btc-bitcoin` and `ltc-litecoin`, not by symbol: a
    second "LTC" entry, `ltc-litecoin-token`, comes later in Coinpaprika's list. The ids are one
    table, a coin a row. VAR has no row: Skarb's VAR wallet has the asset type `DCR` with the market
    `DCR-USDT` (SKARB [`libwallet/utils/config.go:45`][skarb:libwallet/utils/config.go:45],
    [`ui/values/arrays.go:16-20`][skarb:ui/values/arrays.go:16-20]), Decred's price, and a VAR rate
    would need a source of its own.
  - The rate choice Skarb's quick setup stores, "Binance"
    ([`ui/page/start_page.go:901`][skarb:ui/page/start_page.go:901]), is not read.
- **Skarb's own USD spots: no USD, off at `ExchangeRateFetchingEnabled`.** The wallet list's total,
  the wallet page's balance and the send form ask the rate source for any coin, BTC and LTC included
  ([`ui/page/root/wallet_selector_page.go:141-152`][skarb:ui/page/root/wallet_selector_page.go:141-152],
  [`ui/page/wallet/single_wallet_main_page.go:386`][skarb:ui/page/wallet/single_wallet_main_page.go:386],
  [`ui/page/send/page.go:633`][skarb:ui/page/send/page.go:633]), each behind
  `ExchangeRateFetchingEnabled`
  ([`libwallet/assets_config.go:204-207`][skarb:libwallet/assets_config.go:204-207];
  [`ui/page/root/wallet_list.go:298`][skarb:ui/page/root/wallet_list.go:298],
  [`ui/page/root/wallet_selector_page.go:406`][skarb:ui/page/root/wallet_selector_page.go:406],
  [`ui/page/wallet/single_wallet_main_page.go:366`][skarb:ui/page/wallet/single_wallet_main_page.go:366],
  [`ui/page/send/page.go:575-577`][skarb:ui/page/send/page.go:575-577]). It returns false whatever
  is stored, and the spots' code stays, so USD on balances can come later through that one gate.
  False hides their USD, and the wallet list's line under each coin's balance
  ([`ui/page/root/wallet_selector_page.go:404-410`][skarb:ui/page/root/wallet_selector_page.go:404-410]),
  is not drawn, off at the same gate. The trading screens and the refresh loop read "Show USD value"
  instead.
- **Network Privacy.** App settings show the section
  ([`ui/page/settings/app_settings_page.go:200-215`][skarb:ui/page/settings/app_settings_page.go:200-215],
  [`:322-328`][skarb:ui/page/settings/app_settings_page.go:322-328]) with one row, "Show USD value",
  on by default and read from its own stored value only: the Coinpaprika request; off, the loop
  makes none. The section's other rows (the rate choice, Governance API, Exchange API, Fee Rate API,
  VSP API, Update API) stay hidden, and the privacy master switch is gone: a switch appears only
  with the request it stops, and not every request gets one.
- **External fee rate estimates stay on, with no row.** DEX's `apifeefallback` option, on by default
  for the BTC and LTC SPV wallets (DEX
  [`client/asset/btc/btc.go:222-231`][dex:client/asset/btc/btc.go:222-231],
  [`:194`][dex:client/asset/btc/btc.go:194], [`:276`][dex:client/asset/btc/btc.go:276],
  [`client/asset/ltc/ltc.go:68`][dex:client/asset/ltc/ltc.go:68],
  [`client/core/core.go:2983-2998`][dex:client/core/core.go:2983-2998]), asks mempool.space for BTC
  ([`client/asset/btc/btc.go:1960-1967`][dex:client/asset/btc/btc.go:1960-1967]) and blockcypher.com
  on mainnet and simnet or bitcore.io on testnet for LTC
  ([`client/asset/ltc/ltc.go:264-280`][dex:client/asset/ltc/ltc.go:264-280]). Skarb never turns it
  off: off, a bond refund takes the fallback fee every time
  ([`client/asset/btc/btc.go:5342`][dex:client/asset/btc/btc.go:5342]), a refund takes it too, or a
  part of it if the contract is too small to pay it, and the split funding
  transaction takes it when neither the book nor the server gives a rate
  ([`client/core/core.go:5327-5378`][dex:client/core/core.go:5327-5378],
  [`client/asset/btc/btc.go:2519-2524`][dex:client/asset/btc/btc.go:2519-2524]). The fallback is 100
  sat/vB for BTC and LTC alike, since LTC's SPV wallet takes BTC's options and defaults
  ([`:53`][dex:client/asset/btc/btc.go:53], [`:242`][dex:client/asset/btc/btc.go:242],
  [`:465-467`][dex:client/asset/btc/btc.go:465-467]).

**Tests:**

- **`TestUSDLine`.** At 0.00002000 BTC per VAR and a BTC rate of $60 000, the figure is $1.20; with
  no rate or no price, "≈ $—".
- **`TestUSDValue`.** A rate 2 hours old is given, one 2 hours and 1 second old is not; with "Show
  USD value" off, or on testnet, no figure shows.
- **`TestRateSourceOff`.** With "Show USD value" off at start or turned off while the loop runs,
  with trading off, or on testnet or simnet, the refresh loop makes no request. With it on, privacy
  off and "Binance" stored, `ExchangeRateFetchingEnabled` is false.
- **`TestCoinpaprikaIDs`.** On a fixed Coinpaprika reply with `ltc-litecoin` and a later
  `ltc-litecoin-token` at another price, LTC's rate is `ltc-litecoin`'s, and `GetTicker(DCR-USDT)`
  returns nil after two refreshes on that reply.
- **`TestSpotStats`.** For a spot at 0.00002100 BTC per VAR with `Change24` 0.05 and a 24h volume
  of 1 000 VAR: the change is +0.00000100 BTC, the percent +5.00%, the quote volume 0.021 BTC. With
  `Change24` −0.2 at the same rate: −0.00000525 BTC and −20.00%. CP's formulas fail each.

## Step 5. The order book

**Needs** step 4.

The 9 best bids and the 9 best asks, as CP showed (CP
[`ui/page/dcrdex/market.go:43-45`][cp:ui/page/dcrdex/market.go:43-45],
[`:1150-1178`][cp:ui/page/dcrdex/market.go:1150-1178]): price and base-coin quantity, the asks above
the bids, empty rows where a side has fewer. From core's book feed (`SyncBook`, DEX
[`client/core/bookie.go:535`][dex:client/core/bookie.go:535]) and `BestNOrders`
([`client/orderbook/orderbook.go:480`][dex:client/orderbook/orderbook.go:480]), on the Markets
screen beside the order form. A book the server refuses shows "The order book is not available." and
is asked for again after a minute.

**Tests:**

- **`TestBookRows`.** 9 asks and 3 bids give the asks with the lowest next to the bids, and 3 bids
  best first, then 6 empty rows. `TestTradingBook` gives the 9 lowest of 12 asks.

## Step 6. The order form

**Needs** steps 2, 3, 4 and 5, and ships with step 7: without it a booked order has no cancel and
step 1's refusal names a screen that is not there.

- **Kinds.** Buy or sell; limit or market. CP offered both kinds on desktop and market only on the
  phone (CP [`ui/page/dcrdex/market.go:142-157`][cp:ui/page/dcrdex/market.go:142-157]).
- **Quantity** in whole lots, with the market's lot size ("1 Lot = 200 VAR") and the most lots: what
  the wallet can fund (`MaxBuy` at the limit price; for a market buy, the largest count the asks
  hold that `MaxBuy` allows at that count's own price limit, below; `MaxSell`, DEX
  [`client/core/core.go:5154`][dex:client/core/core.go:5154],
  [`:5216`][dex:client/core/core.go:5216]), and no more than the server's limit for the account
  leaves (`TradingLimits`, [`:11267`][dex:client/core/core.go:11267]): `parcelLimit` less
  `userParcels`, or 0 when more is used, times the market's `ParcelSize`, and half of that for a
  market order, an Immediate one and a limit order at or past the best price on the other side,
  which the server counts twice
  ([`server/market/market.go:1841-1854`][dex:server/market/market.go:1841-1854]). The server can
  still refuse the order. Where the server's limit is the lower of the two, the form says so: "With
  your bond and open orders, VARDEX allows 4 more lots now." With more lots typed than the most
  shown, the form does not submit. The order's quantity is lots × lot size for every kind.
- **Limit price**, prefilled with the best price on the other side of the book: the best ask for a
  buy, the best bid for a sell, so an order at it fills now as far as the book holds it and books
  the rest. It is set when the page shows and the form has the market's book, unless a price is
  typed by then. A side or market change drops the price, typed or not, and it is set again the same
  way. While the page stays open, a book update leaves the price as it is; each time the page is
  shown again, a price not typed is set anew. With that side of the book empty at that moment, it is
  the last trade's price, and with no trades yet the field is empty. CP prefilled the mid-gap for a
  buy and the last trade's rate for a sell (CP
  [`ui/page/dcrdex/market.go:1983-2000`][cp:ui/page/dcrdex/market.go:1983-2000]), which books an
  order that may not fill.
- **Limit text:** "A limit order stays in the book only while Skarb runs and is connected to VARDEX.
  Once Skarb has been disconnected for longer than the server's timeout, the server removes the
  order." (DEX
  [`server/auth/auth.go:389-392`][dex:server/auth/auth.go:389-392],
  [`server/dex/dex.go:954`][dex:server/dex/dex.go:954]). The text names no figure, since core does
  not export the server's timeout (DCRDEX's default is 12 minutes,
  [`server/cmd/dcrdex/config.go:56`][dex:server/cmd/dcrdex/config.go:56]).
- **Immediate**, a checkbox on the limit form (core's `TifNow`,
  [`client/core/types.go:1049`][dex:client/core/types.go:1049]): the order fills now at its price
  or better, and the rest is not booked.
- **Market order.** It goes out as a limit order with core's `TifNow`, at its price limit: the price
  of the last book level its lots take, among the asks for a buy and the bids for a sell
  (`BestFill`, [`client/orderbook/orderbook.go:702`][dex:client/orderbook/orderbook.go:702]). What
  does not match at that price or better is not booked. Core's own market order carries no price, so
  it fills at any price once the book has moved. The price limit is a multiple of the rate step, as
  the server takes no other limit order
  ([`server/market/orderrouter.go:258-261`][dex:server/market/orderrouter.go:258-261]). A buy locks
  funds for its whole quantity at the price limit
  ([`client/core/core.go:6365-6367`][dex:client/core/core.go:6365-6367]). If that side of the book
  holds fewer lots than asked for, the form says how many it holds and does not submit: "Only 2 lots
  are on offer." for a buy, "There are bids for only 2 lots." for a sell.
- **What you give and get**, each in its coin: a limit order's at its price rounded down to the rate
  step; a market order's at the prices of the book levels its lots take, marked as an estimate, and
  at the price limit too, for a market buy as the most "You give" can be, for a market sell as the
  least "You get" can be if the order fills in full; all before fees; with the swap and redeem fees,
  each called an estimate (`PreOrder`, given the order `Trade` gets,
  [`client/core/core.go:5776`][dex:client/core/core.go:5776]). The figure is `RealisticWorstCase`
  ([`client/asset/estimation.go:13-22`][dex:client/asset/estimation.go:13-22]): one swap and one
  redeem transaction per lot, and the split's if there is one, at today's rate, so a large order
  usually pays less. When the swap estimate comes back empty, the form asks again with the split
  option on, and the order goes out with that option too. Core returns neither an estimate nor an
  error for a BTC or LTC buy that only a split can fund beside the bond reserve (`PreSwap`,
  [`client/asset/btc/btc.go:2118-2123`][dex:client/asset/btc/btc.go:2118-2123]). If the second
  answer is empty too, the estimate has failed: the form never shows it as a fee of 0. Next to "You
  give" only, for buy and sell, limit and market, step 4's "≈ $…": the BTC or LTC a buy gives times
  that coin's USD rate, the VAR a sell gives times the order's price and the quote coin's USD rate,
  for a market order both from the estimate. "You get" and the fees get none.
- **When the fees are asked for.** Once lots and a price are there, at each change of the form,
  which drops the estimate shown, and once a minute, when the one shown stays until the answer. The
  most lots are read at the same times, and before any lots are typed. A book update changes a
  market order's amounts and price limit at once, and asks for the fees again at once, the ones
  shown staying until the answer. Only one estimate is asked for at a time: what changed meanwhile
  is asked for once the answer is in, and an answer from before a change of the form is not shown. A
  failed estimate shows its error in the fees' place. With no estimate shown, or one over 2 minutes
  old, a click opens no dialog and asks for one.
- **Confirm.** A dialog repeats "You give", with its "≈ $…", "You get" and the fees as the form
  shows them, for a market order also its price limit and "If the price moves before the order is
  matched, it may fill at a worse price, but never past the price limit, or fill in part or not at
  all.", and asks for the startup passphrase, passed to `Trade`
  ([`client/core/core.go:5980`][dex:client/core/core.go:5980]). An empty password works only while
  both wallets are unlocked ([`:6082-6086`][dex:client/core/core.go:6082-6086],
  [`:2261-2264`][dex:client/core/core.go:2261-2264]), and Skarb's lock after a send locks the
  trading account (plan.md step 5). CP also asked each time (CP
  [`ui/page/dcrdex/market.go:1679-1716`][cp:ui/page/dcrdex/market.go:1679-1716]). Until core
  answers, the dialog's buttons are off and it cannot be closed, so that no second order is placed
  meanwhile; quitting Skarb stays possible, as plan.md step 6 has it. Core's refusal, if any,
  shows in the dialog. So does an error after the order went out, as core words it, and not as
  "nothing was placed": the server may have taken the order, but core drops it and never sends its
  preimage, so it cannot match and a second try cannot spend twice; the server counts a missed
  preimage ([`client/core/core.go:6581-6588`][dex:client/core/core.go:6581-6588]). The quantity, the
  price and the split option passed to `Trade` are the ones the dialog was opened with, not
  recomputed from the book.
- **Nothing matched.** On core's `NoMatch` note, sent for a market order or a limit order with
  Immediate ticked, Skarb shows "Nothing matched at your price. The order has ended and its coins
  are free again." Not that nothing was spent: core can fund an order through a split transaction,
  which costs its fee, for VAR by default
  ([`client/asset/mon/mon.go:165-174`][dex:client/asset/mon/mon.go:165-174]), for BTC and LTC only
  to keep a bond reserve
  ([`client/asset/btc/btc.go:2510-2520`][dex:client/asset/btc/btc.go:2510-2520]).
- **In place of the form**, as CP had overlays
  ([`ui/page/dcrdex/market.go:809-848`][cp:ui/page/dcrdex/market.go:809-848]): the VARDEX account
  disabled, with a link to Bond; the server not reached; no live or pending bond, while the
  effective tier is below 1 and there are no penalties, with a link to Bond; a bond waiting for
  confirmations while the effective tier is below 1, with the count; suspended (step 2), with a link
  to Bond; either of the market's two wallets still syncing, VAR included. When more than one
  applies, one shows, in the order the approved screens set. CP's login and add-wallet overlays are
  not needed: plan.md step 5 logs in at start and creates the wallets at turn-on. In a session
  without trading there is no form and nothing to submit: Markets, as every page of the Trading
  group, shows only "Trading is not running this session. Swaps and bond refunds wait until it
  starts: restart Skarb and log in." That wording is being changed: the counterparty's lock time
  runs on meanwhile.

**Tests:**

- **`TestOrderFormAmounts`.** On a market with 200 VAR lots and a rate step of 1, at 3 lots and the
  price typed as "0.00000123" BTC: a limit order's quantity is 60 000 000 000 atoms and its rate the
  typed price rounded down to the rate step, with no `float64` on the way. On a fixed book with asks
  of 1 lot at 0.00000123 and 2 lots at 0.00000124 BTC, a market buy of 3 lots is a limit order with
  `TifNow`, that same quantity and the rate 124; "You give" is 0.00074200 BTC, the sum of the two
  levels, and at most 0.00074400. With bids of 2 lots at 0.00002000 and 3 lots at 0.00000240 BTC, a
  market sell of 3 lots has the rate 240, and "You get" is 0.00848000 BTC and at least 0.00144000.
  With 2 lots on that side, neither submits. With a wallet that funds 3 lots at 0.00000123 and 2 at
  0.00000124, the most lots for a market buy is 2, with 1 lot typed as with 3. With funds for 20
  lots, a parcel size of 4 and a limit of 2 parcels, none used, the most is 8 lots for a limit buy
  below the best ask and 4 for one at it; with 1 parcel used, 4 and 2. After the book has
  changed under an open dialog, the order still has the quantity and the rate the dialog showed.
- **`TestLimitPrefill`.** A buy gets the best ask, a sell the best bid, an empty side the last
  trade's price, and an empty side with no trades nothing; a later book update leaves the price,
  typed or not; the page shown again sets it anew, but not a typed one; a market change empties the
  field until that market's book is there.
- **`TestOrderFees`.** A failed estimate shows its error in the fees' place, and neither with it nor
  with an estimate over 2 minutes old does a click open the dialog; a change of the form drops the
  estimate shown, a book update keeps it until the answer.
- **`TestOrderKinds`**, against the harnesses: a limit buy, a limit sell, a market buy and a market
  sell of 2 lots each, against standing orders a second core places at known rates: each fills 2
  lots. Then the book moves between the dialog and the order: with one of the 2 lots moved past the
  price limit, a market buy fills 1 lot; with both moved past it, a market sell fills none and its
  coins are unlocked. Neither is booked. An immediate limit buy below the best ask shows the message
  for nothing matched, and its History row reads "No match". A BTC buy of the largest count `MaxBuy`
  offers, by a wallet with a bond reserve and one coin, shows a swap fee above 0 and `Trade` takes
  it. After Skarb's lock following a send from the trading account, an order with the passphrase
  given in the dialog succeeds.

## Step 7. My orders and history, with the swap state

**Needs** step 6, and ships with it.

- **Open orders:** CP's columns (CP
  [`ui/page/dcrdex/market.go:1299-1300`][cp:ui/page/dcrdex/market.go:1299-1300]): kind and side,
  pair, age, price, quantity, filled, settled and status, with a cancel button on a booked order
  (`Cancel`, DEX [`client/core/core.go:6744`][dex:client/core/core.go:6744]). Filled is
  `FilledPercent`, since `Order.Filled` counts the part a cancel took too
  ([`client/core/trade.go:1062-1074`][dex:client/core/trade.go:1062-1074]). An order still in its
  epoch is here too, with no cancel button. **History:** canceled, revoked or executed orders with
  no active match; an order with an active match stays open (CP's lists,
  [`ui/page/dcrdex/market.go:1906-1941`][cp:ui/page/dcrdex/market.go:1906-1941]). A limit order the
  server removed while Skarb was offline shows there as revoked: core takes the status the server
  reports when it reconnects ([`client/core/core.go:1067-1134`][dex:client/core/core.go:1067-1134]).
  So do the booked orders of a suspended account that the server unbooks: it revokes them
  ([`server/auth/auth.go:1031-1033`][dex:server/auth/auth.go:1031-1033],
  [`server/market/market.go:2211-2214`][dex:server/market/market.go:2211-2214]), and core marks them
  revoked ([`client/core/core.go:8915-8921`][dex:client/core/core.go:8915-8921]).
- **Market orders.** Core stores the order step 6 sends as an immediate limit order, so its kind
  here is "Limit (immediate)", as for a limit order with Immediate ticked, and its price is the
  price limit; its matches show the prices it filled at.
- **Status.** An executed order with an active match shows "Settling", core's own status text
  ([`client/core/helpers.go:305-312`][dex:client/core/helpers.go:305-312]), in Open orders; it moves
  to History as Executed once its matches end. A booked, canceled or revoked order with an active
  match shows both words, "Booked / Settling" or "Canceled / Settling", as core's text does; an
  order in its epoch shows "Pending", one with a cancel under way "Canceling", with an active match
  "Canceling / Settling". **Known limit:** a cancel that misses its order leaves it booked again,
  with no message. The empty lists read "No open orders" and "No past orders". An immediate order
  that matched nothing is in History as "No match", core's status text for an executed order with
  nothing filled (the same lines). On the server's no-match message core returns its funding coins
  and sends the `NoMatch` note, which has no text of its own, so step 6 gives it one
  ([`client/core/trade.go:833-841`][dex:client/core/trade.go:833-841]).
- **Swap state.** CP showed none beyond the settled percent. Each order opens into its matches, the
  one with its own cancel (`IsCancel`) left out (DEX
  [`client/core/types.go:245-261`][dex:client/core/types.go:245-261]): "Maker" or "Taker", quantity,
  rate, the state in words (below), the transactions so far (swap, the counterparty's swap, redeems,
  refund), and for an active match two times, from the match time and the lock times
  ([`dex/asset.go:75-96`][dex:dex/asset.go:75-96]), each while it applies: until it passes, and not
  on a revoked match without the counterparty's swap, the redeem deadline, by which Skarb must
  redeem the counterparty's contract (for a maker, the taker's lock time less plan.md step 4's
  margin of 1/8 of it, 7 hours after the match on mainnet; for a taker, the maker's lock time, 20
  hours after); and from the user's swap until the user's refund or the maker's redeem, whichever
  side the user is on, is sent, "Your refund from", the refund time of the user's own contract (20
  hours after the match for a maker, 8 for a taker; core sends it once the chain's median time is
  past it). So a maker who waits for a refund sees when it goes out, and not a redeem deadline that
  has passed; plan.md step 6's warning is to show the same two lines. Core's `Match` carries no lock
  time, so Skarb computes both: the redeem deadline as plan.md step 6's warnings do (`redeemBy`,
  SKARB [`libwallet/trading_matches_dex.go:59-70`][skarb:libwallet/trading_matches_dex.go:59-70]),
  the refund time from the same lock times.
- **State words**, from the match status
  ([`dex/order/match.go:76-97`][dex:dex/order/match.go:76-97]) and what is on record, the first that
  applies:
  1. `SwapRefunded`'s line (below).
  2. The user's refund: "Refund sent, waiting for confirmation" while the match is active, which
     only a taker's is, since the maker's redeem can still beat it
     ([`client/core/trade.go:3841-3844`][dex:client/core/trade.go:3841-3844]); else "Refunded", or
     `RefundNotConfirmed`'s line (below).
  3. The user's redeem: "Redeem confirmed" once it is, else for a maker "Complete" once the taker's
     redeem is on record (`CounterRedeem`; core's status says `MatchComplete` before that), else
     "You redeemed".
  4. For a taker whose maker has redeemed, "They redeemed", revoked or not.
  5. "Revoked".
  6. The last swap sent, "Their swap sent" or "Your swap sent"; with none, "Matched".
- **What went wrong.** Core's `Match` has no field for the cases below, and a refund core stopped
  watching looks like a confirmed one. Core stores a note of each, in English, with the order's ID
  in its text ([`client/core/notification.go:82-89`][dex:client/core/notification.go:82-89]), so an
  opened order shows Skarb's own line for each topic stored for it, after a restart too.
  `Notifications` ([`client/core/core.go:4875`][dex:client/core/core.go:4875]) gives the newest of
  all topics, and failed refunds can add hundreds a day, so Skarb asks for 0, which is all of them
  ([`client/db/bolt/db.go:2306-2308`][dex:client/db/bolt/db.go:2306-2308]). A match "waits for its
  refund" below when the user's swap is out, its refund time is past, and no refund, and no redeem
  of either side, is on record. The coin named is the one of the user's swap:

  | Topic | Text | Shown |
  | --- | --- | --- |
  | `RefundNotConfirmed` | "Refund not confirmed. Check your BTC wallet." | On the match whose refund the note names, in place of "Refunded" |
  | `SwapSpent` | "Your swap is already spent. Check your BTC wallet." | On the order, while a match waits for its refund |
  | `RefundFailure` | "The refund failed. Keep Skarb running: it tries again by itself." | On the order, while an active match waits for its refund |
  | `AuditRefused` | "The counterparty's swap failed the check, so Skarb stopped the exchange." | On the order, while a match can be the refused one: the user a taker whose swap is not out, or a maker with no redeem |
  | `MatchRefused` | "A match was refused: it did not fit the order, or this computer's clock is wrong." | On the order |
  | `SwapRefunded` | "The counterparty refunded their swap before you redeemed it." | On the match the note names, in place of its state |

  **Known limits:** core's note of a refused contract names no match, so on an order with several
  the line reads as if all had stopped; and it does not say that a maker's own swap is still out,
  which "Your refund from" shows.

**Tests:**

- **`TestMatchStateLines`.** Each state above gives its words, for a maker and for a taker; a
  revoked taker's match whose maker has redeemed reads "They redeemed", and a maker's that core gave
  up on, with no redeem on record, "Revoked"; a match with the order's own cancel is not listed; on
  mainnet a maker's active match matched at T, with the user's swap sent, shows a redeem deadline of
  T + 7 hours and a refund time of T + 20 hours, a taker's T + 20 and T + 8 hours; at T + 8 hours
  the maker's shows only the refund time.
- **`TestOrderNotes`.** Each topic in the table, stored with the order's ID, gives its line on that
  order and none on another, also with 1 000 later notes stored; the lines of a failed refund and a
  spent swap go once the match has a refund, that of a refused contract once a taker's swap is out;
  a taker's match with a `SwapRefunded` note does not read "Redeem confirmed", nor one with a
  `RefundNotConfirmed` note "Refunded".
- **`TestOrderLists`.** Orders in their epoch, with no cancel button, booked orders and any order
  with an active match are open, an executed one reading Settling, a revoked one "Revoked /
  Settling"; canceled, revoked and executed
  orders with no active match are history, an immediate one with nothing filled reading No match.

**Check**, by hand on the harnesses: a match moves through its states on screen to complete; a
limit order booked, Skarb quit for longer than the harness's 1-minute broadcast timeout, then
restarted, shows in history as revoked.

## Where plan.md's user-facing texts sit

Each text is built in the plan.md step named in the first column; the Screen column says where it
shows.

| plan.md | Text | Screen |
| --- | --- | --- |
| Step 5 | Turn-on refused: no stored mnemonic, watch-only; a startup PIN; core already initialized from another wallet's seed, with "Reset trading data" as its way out; trading not available on this network | A dialog in place of the turn-on dialog, or after it (step 1) |
| Step 5 | A startup passphrase is required | Turn-on dialog, then app settings' startup passphrase (SKARB [`ui/page/settings/app_settings_page.go:419`][skarb:ui/page/settings/app_settings_page.go:419]) |
| Step 5 | One install at a time, a lost DEX database, after a restore, a bond not yet stored by the server or one with less than ~30 days left until its refund date when trading is turned on, keep the computer on, the first BTC and LTC sync | Turn-on dialog, before the confirm |
| Step 5 | The login stage; a failed login or wallet unlock, with its error, a retry and continuing without trading; the line that swaps and bond refunds wait until trading starts | Start screen, in place of the wallet pages ([`ui/page/start_page.go:254-259`][skarb:ui/page/start_page.go:254-259]) |
| Step 5 | Removing the startup passphrase is refused while core is initialized | App settings' startup passphrase switch |
| Step 5 | The trading wallet's spending passphrase change asks for the startup passphrase; any VAR wallet's is refused with the wait line during a turn-on | A prompt of its own, from the wallet's change spending passphrase ([`ui/page/wallet/wallet_settings_page.go:440`][skarb:ui/page/wallet/wallet_settings_page.go:440]) |
| Step 5 | A send refused because an order locked a picked coin | Send confirm dialog ([`ui/page/send/send_confirm_modal.go:100`][skarb:ui/page/send/send_confirm_modal.go:100]) |
| Step 5 | While core runs, with a VARDEX account that is not disabled, a VAR send from the trading account is refused, naming the cause, while core has no server config, and then, with renewal on and VAR the configured bond asset, while core has set no bond reserve; past those, a VAR send from it whose amount and fee together exceed core's available VAR is refused, naming the available amount | Send confirm dialog |
| Step 5 | A ticket purchase from the trading account is refused | Manual purchase dialog ([`ui/page/staking/manual_purchase_modal.go:69`][skarb:ui/page/staking/manual_purchase_modal.go:69]); the ticket buyer's account choice ([`ui/page/staking/stake_modal.go:197`][skarb:ui/page/staking/stake_modal.go:197]) |
| Step 5 | Delete, reset and switch: the refusal with each blocker's way out; the wait line during turn-on and the syncing line (delete, reset and switch); the trading-data line and the dust line | Remove wallet dialog; the Trading section's reset and switch (step 1) |
| Step 5 | Bond renewal off and what follows | Bond (step 2) |
| Step 5 | Disable the account, when core has had no server config since Skarb started | Bond (step 2), named by the refusal |
| Step 6 | Quit with an active match: which swap, until when | plan.md step 6's own warning window, with the redeem deadline, and once step 7 is built both its times; while the user's swap or redeem is due, also that quitting can fail the match and draw a strike |
| Step 6 | Sync off with an active match, at a start too | The wallet's sync toggle ([`ui/page/root/home_page.go:255`][skarb:ui/page/root/home_page.go:255]), same warning |
| Step 6 | Network switch with an active match: the line that the current network's swaps do not progress while Skarb is on the new one | App settings' network switch ([`ui/page/settings/app_settings_page.go:893`][skarb:ui/page/settings/app_settings_page.go:893]), same warning |
| Step 6 | "Skarb cannot keep this computer awake. Turn off sleep in your system settings until your swaps complete." | A banner on every screen of the Trading group |
| Step 7 | "Restoring VARDEX account" | Turn-on progress (step 1) |

Passphrase prompts: the spending and startup passphrases at turn-on (step 1), the startup passphrase
at start (plan.md step 5) and for each reset and switch, both of them for the trading wallet's
removal (step 1); the startup passphrase for an order (step 6), a BTC or LTC send (step 3), a first
bond, disabling and enabling the account (step 2), and the trading wallet's spending passphrase
change (plan.md step 5); the spending passphrase for Skarb's own sends from the trading account, as
today. Turning renewal on or off and the extra bond take none. The startup passphrase's field is
labelled "Startup Password".

## Placed, or dropped with a reason

- **Charts:** out of this release.
- **Server choice:** one server, VARDEX, so CP's server picker and add-server flow
  (CP [`ui/page/dcrdex/market.go:576`][cp:ui/page/dcrdex/market.go:576]) go.
- **CP's "Centralized Exchange" tab and mobile:** out.
- **A one-off extra bond (`PostBond`):** dropped for penalty compensation, step 2.
- **CP's full order book view:** it was never built (CP
  [`ui/page/dcrdex/market.go:1621-1623`][cp:ui/page/dcrdex/market.go:1621-1623]); dropped.
- **USD values:** only on Markets (step 4) and at "You give" on the order form and its confirmation
  (step 6). Balances stay in coins: the wallet header stays as Skarb has it, VAR, then a line per
  SKA, and the BTC and LTC pages (step 3) show their own coin. No cross-coin total, and no USD at
  "You get" or on bonds, fees, sends or History: Skarb's own USD spots stay off (step 4).

## Order and dependencies

- **Step 1** first: the Trading group holds the rest.
- **Steps 2, 3 and 4** need only step 1; step 2's BTC and LTC bonds need step 3.
- **Step 5** needs step 4; **step 6** needs steps 2, 3, 4 and 5; **step 7** needs step 6, and the
  two ship together.

## Not run

Besides step 2's own list, read from code at the versions above, not run: CP's three markets errors;
an order the server removed while Skarb was offline showing as revoked after a restart; an immediate
order that matches nothing ending as "No match"; core's refusal of an order with an empty password
once Skarb has locked the trading account; step 4's fee facts.

[cp:ui/page/dcrdex/dex_onboarding_page.go:765]: https://github.com/crypto-power/cryptopower/blob/8c4ca8b64d23d77a2503f7a79e72fe39442f87c2/ui/page/dcrdex/dex_onboarding_page.go#L765
[cp:ui/page/dcrdex/market.go:1150-1178]: https://github.com/crypto-power/cryptopower/blob/8c4ca8b64d23d77a2503f7a79e72fe39442f87c2/ui/page/dcrdex/market.go#L1150-L1178
[cp:ui/page/dcrdex/market.go:1299-1300]: https://github.com/crypto-power/cryptopower/blob/8c4ca8b64d23d77a2503f7a79e72fe39442f87c2/ui/page/dcrdex/market.go#L1299-L1300
[cp:ui/page/dcrdex/market.go:142-157]: https://github.com/crypto-power/cryptopower/blob/8c4ca8b64d23d77a2503f7a79e72fe39442f87c2/ui/page/dcrdex/market.go#L142-L157
[cp:ui/page/dcrdex/market.go:1679-1716]: https://github.com/crypto-power/cryptopower/blob/8c4ca8b64d23d77a2503f7a79e72fe39442f87c2/ui/page/dcrdex/market.go#L1679-L1716
[cp:ui/page/dcrdex/market.go:1732-1756]: https://github.com/crypto-power/cryptopower/blob/8c4ca8b64d23d77a2503f7a79e72fe39442f87c2/ui/page/dcrdex/market.go#L1732-L1756
[cp:ui/page/dcrdex/market.go:1906-1941]: https://github.com/crypto-power/cryptopower/blob/8c4ca8b64d23d77a2503f7a79e72fe39442f87c2/ui/page/dcrdex/market.go#L1906-L1941
[cp:ui/page/dcrdex/market.go:1983-2000]: https://github.com/crypto-power/cryptopower/blob/8c4ca8b64d23d77a2503f7a79e72fe39442f87c2/ui/page/dcrdex/market.go#L1983-L2000
[cp:ui/page/dcrdex/market.go:43-45]: https://github.com/crypto-power/cryptopower/blob/8c4ca8b64d23d77a2503f7a79e72fe39442f87c2/ui/page/dcrdex/market.go#L43-L45
[cp:ui/page/dcrdex/market.go:576]: https://github.com/crypto-power/cryptopower/blob/8c4ca8b64d23d77a2503f7a79e72fe39442f87c2/ui/page/dcrdex/market.go#L576
[cp:ui/page/dcrdex/market.go:1621-1623]: https://github.com/crypto-power/cryptopower/blob/8c4ca8b64d23d77a2503f7a79e72fe39442f87c2/ui/page/dcrdex/market.go#L1621-L1623
[cp:ui/page/dcrdex/market.go:667-668]: https://github.com/crypto-power/cryptopower/blob/8c4ca8b64d23d77a2503f7a79e72fe39442f87c2/ui/page/dcrdex/market.go#L667-L668
[cp:ui/page/dcrdex/market.go:671-672]: https://github.com/crypto-power/cryptopower/blob/8c4ca8b64d23d77a2503f7a79e72fe39442f87c2/ui/page/dcrdex/market.go#L671-L672
[cp:ui/page/dcrdex/market.go:700]: https://github.com/crypto-power/cryptopower/blob/8c4ca8b64d23d77a2503f7a79e72fe39442f87c2/ui/page/dcrdex/market.go#L700
[cp:ui/page/dcrdex/market.go:809-848]: https://github.com/crypto-power/cryptopower/blob/8c4ca8b64d23d77a2503f7a79e72fe39442f87c2/ui/page/dcrdex/market.go#L809-L848
[dex:client/core/account.go:51]: https://github.com/monetarium/monetarium-dex/blob/c5ba192eea790672e1a3037daa03159f4fac5b4e/client/core/account.go#L51
[dex:client/core/bond.go:1137]: https://github.com/monetarium/monetarium-dex/blob/c5ba192eea790672e1a3037daa03159f4fac5b4e/client/core/bond.go#L1137
[dex:client/core/bond.go:1336-1340]: https://github.com/monetarium/monetarium-dex/blob/c5ba192eea790672e1a3037daa03159f4fac5b4e/client/core/bond.go#L1336-L1340
[dex:client/core/bond.go:300-303]: https://github.com/monetarium/monetarium-dex/blob/c5ba192eea790672e1a3037daa03159f4fac5b4e/client/core/bond.go#L300-L303
[dex:client/core/bond.go:1369]: https://github.com/monetarium/monetarium-dex/blob/c5ba192eea790672e1a3037daa03159f4fac5b4e/client/core/bond.go#L1369
[dex:client/core/bond.go:1399-1402]: https://github.com/monetarium/monetarium-dex/blob/c5ba192eea790672e1a3037daa03159f4fac5b4e/client/core/bond.go#L1399-L1402
[dex:client/core/bond.go:1424-1427]: https://github.com/monetarium/monetarium-dex/blob/c5ba192eea790672e1a3037daa03159f4fac5b4e/client/core/bond.go#L1424-L1427
[dex:client/core/bond.go:1557-1585]: https://github.com/monetarium/monetarium-dex/blob/c5ba192eea790672e1a3037daa03159f4fac5b4e/client/core/bond.go#L1557-L1585
[dex:client/core/bond.go:433-454]: https://github.com/monetarium/monetarium-dex/blob/c5ba192eea790672e1a3037daa03159f4fac5b4e/client/core/bond.go#L433-L454
[dex:client/core/bond.go:646-648]: https://github.com/monetarium/monetarium-dex/blob/c5ba192eea790672e1a3037daa03159f4fac5b4e/client/core/bond.go#L646-L648
[dex:client/core/bookie.go:535]: https://github.com/monetarium/monetarium-dex/blob/c5ba192eea790672e1a3037daa03159f4fac5b4e/client/core/bookie.go#L535
[dex:client/core/core.go:1067-1134]: https://github.com/monetarium/monetarium-dex/blob/fdc27ee7f996cd5f657009cc487e0c68a2f6a462/client/core/core.go#L1067-L1134
[dex:client/core/core.go:2261-2264]: https://github.com/monetarium/monetarium-dex/blob/fdc27ee7f996cd5f657009cc487e0c68a2f6a462/client/core/core.go#L2261-L2264
[dex:client/core/core.go:4019]: https://github.com/monetarium/monetarium-dex/blob/c5ba192eea790672e1a3037daa03159f4fac5b4e/client/core/core.go#L4019
[dex:client/core/core.go:5396]: https://github.com/monetarium/monetarium-dex/blob/c5ba192eea790672e1a3037daa03159f4fac5b4e/client/core/core.go#L5396
[dex:client/core/core.go:5562]: https://github.com/monetarium/monetarium-dex/blob/c5ba192eea790672e1a3037daa03159f4fac5b4e/client/core/core.go#L5562
[dex:client/core/core.go:5846]: https://github.com/monetarium/monetarium-dex/blob/c5ba192eea790672e1a3037daa03159f4fac5b4e/client/core/core.go#L5846
[dex:client/core/core.go:5980]: https://github.com/monetarium/monetarium-dex/blob/fdc27ee7f996cd5f657009cc487e0c68a2f6a462/client/core/core.go#L5980
[dex:client/core/core.go:6082-6086]: https://github.com/monetarium/monetarium-dex/blob/fdc27ee7f996cd5f657009cc487e0c68a2f6a462/client/core/core.go#L6082-L6086
[dex:client/core/core.go:5971-5972]: https://github.com/monetarium/monetarium-dex/blob/c5ba192eea790672e1a3037daa03159f4fac5b4e/client/core/core.go#L5971-L5972
[dex:client/core/core.go:6744]: https://github.com/monetarium/monetarium-dex/blob/fdc27ee7f996cd5f657009cc487e0c68a2f6a462/client/core/core.go#L6744
[dex:client/core/core.go:7180]: https://github.com/monetarium/monetarium-dex/blob/c5ba192eea790672e1a3037daa03159f4fac5b4e/client/core/core.go#L7180
[dex:client/core/locale_ntfn.go:277-280]: https://github.com/monetarium/monetarium-dex/blob/c5ba192eea790672e1a3037daa03159f4fac5b4e/client/core/locale_ntfn.go#L277-L280
[dex:client/core/types.go:106-118]: https://github.com/monetarium/monetarium-dex/blob/c5ba192eea790672e1a3037daa03159f4fac5b4e/client/core/types.go#L106-L118
[dex:client/core/types.go:212-218]: https://github.com/monetarium/monetarium-dex/blob/c5ba192eea790672e1a3037daa03159f4fac5b4e/client/core/types.go#L212-L218
[dex:client/core/types.go:245-261]: https://github.com/monetarium/monetarium-dex/blob/fdc27ee7f996cd5f657009cc487e0c68a2f6a462/client/core/types.go#L245-L261
[dex:client/core/types.go:710]: https://github.com/monetarium/monetarium-dex/blob/c5ba192eea790672e1a3037daa03159f4fac5b4e/client/core/types.go#L710
[dex:client/orderbook/orderbook.go:480]: https://github.com/monetarium/monetarium-dex/blob/c5ba192eea790672e1a3037daa03159f4fac5b4e/client/orderbook/orderbook.go#L480
[dex:client/webserver/site/src/js/markets.ts:3619]: https://github.com/monetarium/monetarium-dex/blob/c5ba192eea790672e1a3037daa03159f4fac5b4e/client/webserver/site/src/js/markets.ts#L3619
[dex:client/webserver/site/src/js/wallets.ts:1581]: https://github.com/monetarium/monetarium-dex/blob/c5ba192eea790672e1a3037daa03159f4fac5b4e/client/webserver/site/src/js/wallets.ts#L1581
[dex:dex/asset.go:75-96]: https://github.com/monetarium/monetarium-dex/blob/fdc27ee7f996cd5f657009cc487e0c68a2f6a462/dex/asset.go#L75-L96
[dex:dex/candles/candles.go:177]: https://github.com/monetarium/monetarium-dex/blob/c5ba192eea790672e1a3037daa03159f4fac5b4e/dex/candles/candles.go#L177
[dex:dex/msgjson/types.go:1288-1298]: https://github.com/monetarium/monetarium-dex/blob/c5ba192eea790672e1a3037daa03159f4fac5b4e/dex/msgjson/types.go#L1288-L1298
[dex:dex/order/match.go:76-97]: https://github.com/monetarium/monetarium-dex/blob/fdc27ee7f996cd5f657009cc487e0c68a2f6a462/dex/order/match.go#L76-L97
[dex:server/account/account.go:187-189]: https://github.com/monetarium/monetarium-dex/blob/c5ba192eea790672e1a3037daa03159f4fac5b4e/server/account/account.go#L187-L189
[dex:server/auth/auth.go:389-392]: https://github.com/monetarium/monetarium-dex/blob/fdc27ee7f996cd5f657009cc487e0c68a2f6a462/server/auth/auth.go#L389-L392
[dex:server/cmd/dcrdex/config.go:56]: https://github.com/monetarium/monetarium-dex/blob/fdc27ee7f996cd5f657009cc487e0c68a2f6a462/server/cmd/dcrdex/config.go#L56
[dex:server/dex/dex.go:954]: https://github.com/monetarium/monetarium-dex/blob/fdc27ee7f996cd5f657009cc487e0c68a2f6a462/server/dex/dex.go#L954
[dex:server/market/orderrouter.go:234]: https://github.com/monetarium/monetarium-dex/blob/c5ba192eea790672e1a3037daa03159f4fac5b4e/server/market/orderrouter.go#L234
[dex:server/market/orderrouter.go:343]: https://github.com/monetarium/monetarium-dex/blob/c5ba192eea790672e1a3037daa03159f4fac5b4e/server/market/orderrouter.go#L343
[skarb:ui/page/root/home_page.go:255]: https://github.com/monetarium/skarb-wallet/blob/97cac0abbb2bfbcc118f0683dbe68685b18c6443/ui/page/root/home_page.go#L255
[skarb:ui/page/root/home_page.go:534-614]: https://github.com/monetarium/skarb-wallet/blob/97cac0abbb2bfbcc118f0683dbe68685b18c6443/ui/page/root/home_page.go#L534-L614
[skarb:ui/page/send/send_confirm_modal.go:100]: https://github.com/monetarium/skarb-wallet/blob/97cac0abbb2bfbcc118f0683dbe68685b18c6443/ui/page/send/send_confirm_modal.go#L100
[skarb:ui/page/settings/app_settings_page.go:419]: https://github.com/monetarium/skarb-wallet/blob/97cac0abbb2bfbcc118f0683dbe68685b18c6443/ui/page/settings/app_settings_page.go#L419
[skarb:ui/page/staking/manual_purchase_modal.go:69]: https://github.com/monetarium/skarb-wallet/blob/97cac0abbb2bfbcc118f0683dbe68685b18c6443/ui/page/staking/manual_purchase_modal.go#L69
[skarb:ui/page/staking/stake_modal.go:197]: https://github.com/monetarium/skarb-wallet/blob/97cac0abbb2bfbcc118f0683dbe68685b18c6443/ui/page/staking/stake_modal.go#L197
[skarb:ui/page/start_page.go:254-259]: https://github.com/monetarium/skarb-wallet/blob/97cac0abbb2bfbcc118f0683dbe68685b18c6443/ui/page/start_page.go#L254-L259
[skarb:ui/page/wallet/single_wallet_main_page.go:85-108]: https://github.com/monetarium/skarb-wallet/blob/97cac0abbb2bfbcc118f0683dbe68685b18c6443/ui/page/wallet/single_wallet_main_page.go#L85-L108
[skarb:ui/page/wallet/wallet_settings_page.go:440]: https://github.com/monetarium/skarb-wallet/blob/97cac0abbb2bfbcc118f0683dbe68685b18c6443/ui/page/wallet/wallet_settings_page.go#L440
[skarb:ui/values/strings_test.go:10-18]: https://github.com/monetarium/skarb-wallet/blob/97cac0abbb2bfbcc118f0683dbe68685b18c6443/ui/values/strings_test.go#L10-L18
[dex:client/core/bond.go:1239]: https://github.com/monetarium/monetarium-dex/blob/c5ba192eea790672e1a3037daa03159f4fac5b4e/client/core/bond.go#L1239
[dex:client/core/bond.go:1319-1322]: https://github.com/monetarium/monetarium-dex/blob/c5ba192eea790672e1a3037daa03159f4fac5b4e/client/core/bond.go#L1319-L1322
[dex:client/core/bond.go:670-676]: https://github.com/monetarium/monetarium-dex/blob/c5ba192eea790672e1a3037daa03159f4fac5b4e/client/core/bond.go#L670-L676
[dex:dex/calc/convert.go:24]: https://github.com/monetarium/monetarium-dex/blob/c5ba192eea790672e1a3037daa03159f4fac5b4e/dex/calc/convert.go#L24
[dex:client/core/bond.go:1263-1264]: https://github.com/monetarium/monetarium-dex/blob/c5ba192eea790672e1a3037daa03159f4fac5b4e/client/core/bond.go#L1263-L1264
[skarb:ui/page/wallet/single_wallet_main_page.go:816]: https://github.com/monetarium/skarb-wallet/blob/97cac0abbb2bfbcc118f0683dbe68685b18c6443/ui/page/wallet/single_wallet_main_page.go#L816
[skarb:ui/page/receive/receive_page.go:164-172]: https://github.com/monetarium/skarb-wallet/blob/97cac0abbb2bfbcc118f0683dbe68685b18c6443/ui/page/receive/receive_page.go#L164-L172
[skarb:ui/page/settings/app_settings_page.go:893]: https://github.com/monetarium/skarb-wallet/blob/97cac0abbb2bfbcc118f0683dbe68685b18c6443/ui/page/settings/app_settings_page.go#L893
[dex:client/core/types.go:1049]: https://github.com/monetarium/monetarium-dex/blob/fdc27ee7f996cd5f657009cc487e0c68a2f6a462/client/core/types.go#L1049
[dex:server/auth/auth.go:1031-1033]: https://github.com/monetarium/monetarium-dex/blob/fdc27ee7f996cd5f657009cc487e0c68a2f6a462/server/auth/auth.go#L1031-L1033
[dex:server/market/market.go:2211-2214]: https://github.com/monetarium/monetarium-dex/blob/fdc27ee7f996cd5f657009cc487e0c68a2f6a462/server/market/market.go#L2211-L2214
[dex:client/core/core.go:8915-8921]: https://github.com/monetarium/monetarium-dex/blob/fdc27ee7f996cd5f657009cc487e0c68a2f6a462/client/core/core.go#L8915-L8921
[dex:client/core/helpers.go:305-312]: https://github.com/monetarium/monetarium-dex/blob/fdc27ee7f996cd5f657009cc487e0c68a2f6a462/client/core/helpers.go#L305-L312
[dex:client/asset/btc/btc.go:194]: https://github.com/monetarium/monetarium-dex/blob/c5ba192eea790672e1a3037daa03159f4fac5b4e/client/asset/btc/btc.go#L194
[dex:client/asset/btc/btc.go:1960-1967]: https://github.com/monetarium/monetarium-dex/blob/c5ba192eea790672e1a3037daa03159f4fac5b4e/client/asset/btc/btc.go#L1960-L1967
[dex:client/asset/btc/btc.go:222-231]: https://github.com/monetarium/monetarium-dex/blob/c5ba192eea790672e1a3037daa03159f4fac5b4e/client/asset/btc/btc.go#L222-L231
[dex:client/asset/btc/btc.go:276]: https://github.com/monetarium/monetarium-dex/blob/c5ba192eea790672e1a3037daa03159f4fac5b4e/client/asset/btc/btc.go#L276
[dex:client/asset/btc/btc.go:53]: https://github.com/monetarium/monetarium-dex/blob/c5ba192eea790672e1a3037daa03159f4fac5b4e/client/asset/btc/btc.go#L53
[dex:client/asset/ltc/ltc.go:264-280]: https://github.com/monetarium/monetarium-dex/blob/c5ba192eea790672e1a3037daa03159f4fac5b4e/client/asset/ltc/ltc.go#L264-L280
[dex:client/asset/ltc/ltc.go:68]: https://github.com/monetarium/monetarium-dex/blob/c5ba192eea790672e1a3037daa03159f4fac5b4e/client/asset/ltc/ltc.go#L68
[dex:client/core/core.go:2983-2998]: https://github.com/monetarium/monetarium-dex/blob/c5ba192eea790672e1a3037daa03159f4fac5b4e/client/core/core.go#L2983-L2998
[skarb:libwallet/utils/config.go:45]: https://github.com/monetarium/skarb-wallet/blob/97cac0abbb2bfbcc118f0683dbe68685b18c6443/libwallet/utils/config.go#L45
[skarb:ui/page/root/wallet_selector_page.go:141-152]: https://github.com/monetarium/skarb-wallet/blob/97cac0abbb2bfbcc118f0683dbe68685b18c6443/ui/page/root/wallet_selector_page.go#L141-L152
[skarb:ui/page/send/page.go:575-577]: https://github.com/monetarium/skarb-wallet/blob/97cac0abbb2bfbcc118f0683dbe68685b18c6443/ui/page/send/page.go#L575-L577
[skarb:ui/page/start_page.go:901]: https://github.com/monetarium/skarb-wallet/blob/97cac0abbb2bfbcc118f0683dbe68685b18c6443/ui/page/start_page.go#L901
[skarb:ui/page/wallet/single_wallet_main_page.go:386]: https://github.com/monetarium/skarb-wallet/blob/97cac0abbb2bfbcc118f0683dbe68685b18c6443/ui/page/wallet/single_wallet_main_page.go#L386
[skarb:ui/values/arrays.go:16-20]: https://github.com/monetarium/skarb-wallet/blob/97cac0abbb2bfbcc118f0683dbe68685b18c6443/ui/values/arrays.go#L16-L20
[skarb:ui/page/root/wallet_list.go:298]: https://github.com/monetarium/skarb-wallet/blob/97cac0abbb2bfbcc118f0683dbe68685b18c6443/ui/page/root/wallet_list.go#L298
[skarb:ui/page/root/wallet_selector_page.go:406]: https://github.com/monetarium/skarb-wallet/blob/97cac0abbb2bfbcc118f0683dbe68685b18c6443/ui/page/root/wallet_selector_page.go#L406
[skarb:ui/page/send/page.go:633]: https://github.com/monetarium/skarb-wallet/blob/97cac0abbb2bfbcc118f0683dbe68685b18c6443/ui/page/send/page.go#L633
[skarb:ui/page/wallet/single_wallet_main_page.go:366]: https://github.com/monetarium/skarb-wallet/blob/97cac0abbb2bfbcc118f0683dbe68685b18c6443/ui/page/wallet/single_wallet_main_page.go#L366
[dex:client/asset/btc/btc.go:242]: https://github.com/monetarium/monetarium-dex/blob/c5ba192eea790672e1a3037daa03159f4fac5b4e/client/asset/btc/btc.go#L242
[dex:client/asset/btc/btc.go:465-467]: https://github.com/monetarium/monetarium-dex/blob/c5ba192eea790672e1a3037daa03159f4fac5b4e/client/asset/btc/btc.go#L465-L467
[dex:client/asset/btc/btc.go:5342]: https://github.com/monetarium/monetarium-dex/blob/c5ba192eea790672e1a3037daa03159f4fac5b4e/client/asset/btc/btc.go#L5342
[dex:client/asset/btc/btc.go:2519-2524]: https://github.com/monetarium/monetarium-dex/blob/c5ba192eea790672e1a3037daa03159f4fac5b4e/client/asset/btc/btc.go#L2519-L2524
[dex:client/core/core.go:5327-5378]: https://github.com/monetarium/monetarium-dex/blob/c5ba192eea790672e1a3037daa03159f4fac5b4e/client/core/core.go#L5327-L5378
[dex:client/core/core.go:5154]: https://github.com/monetarium/monetarium-dex/blob/fdc27ee7f996cd5f657009cc487e0c68a2f6a462/client/core/core.go#L5154
[dex:client/core/core.go:5216]: https://github.com/monetarium/monetarium-dex/blob/fdc27ee7f996cd5f657009cc487e0c68a2f6a462/client/core/core.go#L5216
[dex:client/orderbook/orderbook.go:702]: https://github.com/monetarium/monetarium-dex/blob/fdc27ee7f996cd5f657009cc487e0c68a2f6a462/client/orderbook/orderbook.go#L702
[dex:server/market/orderrouter.go:258-261]: https://github.com/monetarium/monetarium-dex/blob/fdc27ee7f996cd5f657009cc487e0c68a2f6a462/server/market/orderrouter.go#L258-L261
[dex:client/core/core.go:6365-6367]: https://github.com/monetarium/monetarium-dex/blob/fdc27ee7f996cd5f657009cc487e0c68a2f6a462/client/core/core.go#L6365-L6367
[dex:client/core/core.go:5776]: https://github.com/monetarium/monetarium-dex/blob/fdc27ee7f996cd5f657009cc487e0c68a2f6a462/client/core/core.go#L5776
[dex:client/core/trade.go:833-841]: https://github.com/monetarium/monetarium-dex/blob/fdc27ee7f996cd5f657009cc487e0c68a2f6a462/client/core/trade.go#L833-L841
[skarb:libwallet/trading_matches_dex.go:59-70]: https://github.com/monetarium/skarb-wallet/blob/852b339a0c08a2f40a32b442c22eb48a7b5d872c/libwallet/trading_matches_dex.go#L59-L70
[dex:client/asset/btc/btc.go:2118-2123]: https://github.com/monetarium/monetarium-dex/blob/fdc27ee7f996cd5f657009cc487e0c68a2f6a462/client/asset/btc/btc.go#L2118-L2123
[dex:client/asset/btc/btc.go:2510-2520]: https://github.com/monetarium/monetarium-dex/blob/fdc27ee7f996cd5f657009cc487e0c68a2f6a462/client/asset/btc/btc.go#L2510-L2520
[dex:client/asset/mon/mon.go:165-174]: https://github.com/monetarium/monetarium-dex/blob/fdc27ee7f996cd5f657009cc487e0c68a2f6a462/client/asset/mon/mon.go#L165-L174
[dex:client/core/core.go:11267]: https://github.com/monetarium/monetarium-dex/blob/fdc27ee7f996cd5f657009cc487e0c68a2f6a462/client/core/core.go#L11267
[dex:client/core/core.go:4875]: https://github.com/monetarium/monetarium-dex/blob/fdc27ee7f996cd5f657009cc487e0c68a2f6a462/client/core/core.go#L4875
[dex:client/core/core.go:6581-6588]: https://github.com/monetarium/monetarium-dex/blob/fdc27ee7f996cd5f657009cc487e0c68a2f6a462/client/core/core.go#L6581-L6588
[dex:client/core/notification.go:82-89]: https://github.com/monetarium/monetarium-dex/blob/fdc27ee7f996cd5f657009cc487e0c68a2f6a462/client/core/notification.go#L82-L89
[dex:client/core/trade.go:1062-1074]: https://github.com/monetarium/monetarium-dex/blob/fdc27ee7f996cd5f657009cc487e0c68a2f6a462/client/core/trade.go#L1062-L1074
[dex:client/core/trade.go:3841-3844]: https://github.com/monetarium/monetarium-dex/blob/fdc27ee7f996cd5f657009cc487e0c68a2f6a462/client/core/trade.go#L3841-L3844
[dex:client/db/bolt/db.go:2306-2308]: https://github.com/monetarium/monetarium-dex/blob/fdc27ee7f996cd5f657009cc487e0c68a2f6a462/client/db/bolt/db.go#L2306-L2308
[dex:server/market/market.go:1841-1854]: https://github.com/monetarium/monetarium-dex/blob/fdc27ee7f996cd5f657009cc487e0c68a2f6a462/server/market/market.go#L1841-L1854
[skarb:libwallet/rate_source.go:66-116]: https://github.com/monetarium/skarb-wallet/blob/a42ec1ecf55fc1d0db9200b2c5782dd122155926/libwallet/rate_source.go#L66-L116
[skarb:ui/page/root/home_page.go:692-699]: https://github.com/monetarium/skarb-wallet/blob/a42ec1ecf55fc1d0db9200b2c5782dd122155926/ui/page/root/home_page.go#L692-L699
[skarb:ui/page/wallet/wallet_settings_page.go:503-616]: https://github.com/monetarium/skarb-wallet/blob/a42ec1ecf55fc1d0db9200b2c5782dd122155926/ui/page/wallet/wallet_settings_page.go#L503-L616
[dex:client/asset/estimation.go:13-22]: https://github.com/monetarium/monetarium-dex/blob/fdc27ee7f996cd5f657009cc487e0c68a2f6a462/client/asset/estimation.go#L13-L22
[skarb:libwallet/assets_config.go:204-207]: https://github.com/monetarium/skarb-wallet/blob/a42ec1ecf55fc1d0db9200b2c5782dd122155926/libwallet/assets_config.go#L204-L207
[skarb:ui/page/root/wallet_selector_page.go:404-410]: https://github.com/monetarium/skarb-wallet/blob/a42ec1ecf55fc1d0db9200b2c5782dd122155926/ui/page/root/wallet_selector_page.go#L404-L410
[skarb:ui/page/settings/app_settings_page.go:200-215]: https://github.com/monetarium/skarb-wallet/blob/a42ec1ecf55fc1d0db9200b2c5782dd122155926/ui/page/settings/app_settings_page.go#L200-L215
[skarb:ui/page/settings/app_settings_page.go:322-328]: https://github.com/monetarium/skarb-wallet/blob/a42ec1ecf55fc1d0db9200b2c5782dd122155926/ui/page/settings/app_settings_page.go#L322-L328
