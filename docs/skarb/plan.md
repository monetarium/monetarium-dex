# Skarb stage: plan

VAR/BTC and VAR/LTC trading inside the Skarb wallet, on desktop. This file is the work order for
[`invariants.md`](invariants.md) items 11-15; the shape they assume (desktop only, BTC and LTC
through DCRDEX's native SPV wallets, one backup, a dedicated VAR trading account, DEX login at
start, lock times of 8 and 20 hours on mainnet) holds here unchanged. SKA trading and mobile trading
are later stages.

Not covered here: Skarb's trading screens (markets, the order form, the BTC and LTC wallet pages,
the choice of bond coin, a "Trading" badge on the trading wallet), which get a plan of their own:
[`screens.md`](screens.md).
The steps below build what items 11-15 need underneath them.

Each step below ends when its named tests pass. As in the PoC plan
([`../var-port/plan.md`](../var-port/plan.md)), each test for an item is written before the code
it guards and is first seen failing for the reason the item names. Each step is one PR or more
into the repository it names.

Versions read, each citation linking to the file at that commit:

- DEX = this repository, `main` at `59769704`; `client/asset/mon/hostwallet.go`, which step 3
  added, at `c5ba192e`; the estimate's dust check in `client/asset/btc/btc.go` at `02322fb6`
- SKARB = `skarb-wallet` `97cac0ab` (main); what steps 5-7 built, read at `a42ec1ec`; the passphrase
  change's rollback in `libwallet/assets/wallet/wallet_shared.go` at `58a7a95c`
- WAL = `monetarium-wallet` `2c5d237e` (main)

Before step 5 Skarb had no DEX code: the DCRDEX integration it inherited from Cryptopower was
removed, and stubs stood in for it (SKARB
[`libwallet/phase1_stubs.go:1-6`][skarb:libwallet/phase1_stubs.go:1-6]). Steps 5 and 6 add it
back on this repository's fork.

## Step 1. A wallet release with both of item 11's fixes, `monetarium-wallet`

Item 11's maturity and dust fixes landed on wallet main; `v1.3.15` is the first tag with both.
Skarb's vendored copy was `v1.3.10` plus local changes, among them one that drops duplicate
transaction messages from a peer instead of disconnecting it (SKARB
[`go.mod:127-132`][skarb:go.mod:127-132]), and others in SPV relay, coin selection, the
spendable-output list, VSP fee payment and transaction queries.

The port into wallet main, with related wallet fixes, is merged at WAL: wallet PRs #25-#32,
PRs #34-#37, #39, #40 and #47-#52, with #54 (a test fix) and #56 (a vspd client bump), and the
follow-up fixes, PRs #64-#71, #78, #81, #83 and #84. The copy's change for duplicate
transaction messages is dropped, and wallet main still disconnects a peer for an unrequested transaction
(WAL [`p2p/peering.go:1255-1259`][wallet:p2p/peering.go:1255-1259]): the dropped change
tolerated the same transaction arriving twice, and wallet PR #24, in `v1.3.14`, fixed a
different cause of the same disconnect.
The release is done:

- Wallet `v1.3.15` was released on 2026-11-30 with node and ctl, which the release script
  releases together. It is cut on a wallet main commit past WAL, by a commit that pins the
  wallet to node `v1.3.15` and bumps the version constants, so it has the maturity and dust
  fixes.
- Skarb was run on testnet on the release, in step 2's PR (`monetarium/skarb-wallet` #74): SPV
  sync, VAR and SKA1 sends, and a ticket bought through the testnet VSP with its fee mined. No
  "received unrequested tx" disconnect was seen; one in the SPV log would reopen the dropped
  duplicate-message change above.

**Done:** this repository's pins (PoC plan, Versions) moved to that release, with the PoC
plan's step 1a per-PR harness job green, in `monetarium/monetarium-dex` #64.

## Step 2. Skarb on the wallet release, `skarb-wallet`

Skarb drops `_vendored/monetarium-wallet` and the `replace` line, takes the step 1 tag and the
node release that tag pins, and a Skarb Wallet release is cut on it. Importing this repository
later pulls in the same node and wallet release; the vendored copy was `v1.3.10` on node modules `v1.3.6`.

**Tests**, item 11, on simnet (coinbase maturity 16), in `skarb-wallet`:

- **Maturity.** A Skarb wallet that receives a transaction with an expiry must not select its
  output before maturity in a ticket purchase, which uses the wallet's own input selection (a
  regular send already skips it). The pass condition is "coin not selected": the purchase is
  then funded from other coins or refused.
- **Dust.** A Skarb-built transaction (a send, a ticket, a VSP fee) must carry no change the
  node calls dust: either no change output, or change of at least the node's threshold. The case
  is change just above the vendored copy's threshold and below the node's.

**Done:** the tests pass on wallet `v1.3.15`, as `TestSimnetMaturity` and the three
`TestSimnetDust*` cases in `libwallet/simnet_harness_test.go` (`monetarium/skarb-wallet` #74,
merged on 2026-12-02). The file is behind the `simnetharness` build tag and needs a
`monetarium-node` binary, so a plain `go test` does not run it. On the vendored copy the
maturity case bought the ticket instead of refusing, the node did not hold the send or the ticket
(the wallet reported both as published), and the VSP fee case failed earlier, so it was not seen
failing for dust; it pays the fee from a separate coin, not from the split's
output as mainnet does. Skarb Wallet 0.1.8, built on wallet `v1.3.15`, was released the same day.

## Step 3. A VAR wallet type over a host's in-process wallet, `client/asset/mon`

Item 12. A new wallet type in `client/asset/mon` takes an already open `monetarium-wallet`
wallet, its sync and an account number from the host, and runs the native SPV wallet's code
over them: funding, balance, confirmations and signing are `spvWallet`'s, so the Monetarium
rules stay in the driver. The type differs from the native one only where the host owns things:

- it neither creates, opens nor closes the wallet or any account in it, and does not start its
  own sync;
- it funds and receives from the given account only;
- it unlocks and locks only that account, which carries its own passphrase, set by Skarb (step
  5). A Skarb account has none, and the wallet refuses a per-account unlock without one (WAL
  [`wallet/udb/addressmanager.go:1614-1617`][wallet:wallet/udb/addressmanager.go:1614-1617]),
  so the native type's account setup and unlock do not carry over unchanged;
- it is not seeded, and it supports a password change. Core refuses a password change on a
  seeded type (DEX [`client/core/core.go:3949-3951`][dex:client/core/core.go:3949-3951]), and
  the native type is seeded ([`client/asset/mon/mon.go:284`][dex:client/asset/mon/mon.go:284]).
  Item 15's passphrase-change step needs this.

Core opens a wallet only through the driver, from a type and string settings, so the host hands
the open wallet over first: an exported function in `client/asset/mon` that the host calls with
the wallet, its sync and the account before core opens wallets; the new type's `Open` takes
what was handed over and fails if nothing was. Skarb uses this type and supplies no `Wallet` of
its own through `RegisterCustomWallet` (DEX
[`client/asset/mon/wallet.go:38`][dex:client/asset/mon/wallet.go:38]).

**Tests:**

- **Item 12, unit.** The parts of the driver's SPV-wallet tests for item 12's three rules that
  use one account run on the new type as a third seam, over the mock wallet the SPV seam uses
  (the harness tests cover the hand-over): `TestSPVFundingIgnoresSKA`,
  `TestSPVStakerFeeNotSelected`, `TestStakerFeeNotAvailable` and
  `TestSwapConfirmationsSPVCredit`.
- **Item 12, harness.** In `client/asset/mon/simnet_test.go`, the parts of the PoC plan's step 7
  tests that run on the native SPV wallet within one account also run on the new type over an
  in-process wallet the test opens:
  `TestBroadcastEachKind`, `TestDustChangeNode`, `TestChainedSwapsReserve`,
  `TestSPVMinedSKAContract` and `TestSKAWalletFunding`.
- **Item 12, account.** A second account of the same wallet holds VAR: no funding, send or
  withdrawal may spend from it.
- **Password change**, in `client/core` with the new type: the test unlocks the account
  through core, changes the account's passphrase in the in-process wallet and locks it; core's
  `SetWalletPassword` with the new one must then succeed and the old one must fail (for the
  native type it fails as seeded). After locking the account again, core's next unlock must use
  the new one.

Only the tests named above are repeated; the PoC's items 9 and 10 do not depend on the wallet
type.

**Done when** these tests pass, on a fresh harness, twice.

## Step 4. The maker's redeem margin, `client/core`

Item 15's maker case. The maker redeems the taker's contract first, and before this step core
stopped it only once the local clock had passed that contract's lock time (DEX
[`client/core/trade.go:1159-1164`][dex:client/core/trade.go:1159-1164],
[`:1644-1650`][dex:client/core/trade.go:1644-1650]). A redeem sent just before then revealed the
secret, and on Bitcoin or Litecoin the taker's refund could replace it while it was unconfirmed.

The change, in the maker branch of `isRedeemable`
([`:1626-1650`][dex:client/core/trade.go:1626-1650]): the maker treats the taker's contract as
expired once its lock time is less than 1/8 of the taker's lock time ahead of the local clock (1
hour at the 8-hour default). `counterPartyConfirms`, which computes the expiry, also serves the
taker's swap check, which keeps the check it has. Core then self-revokes the match as for an expired
contract, and both sides refund after their own lock times: on a match it has not yet tried to
redeem, the maker loses time and its swap and refund fees, not the traded coins, and may take a
strike. The server does not know the margin: when the maker has not redeemed before the margin
starts, the server fails the match once the taker's swap has been confirmed for the broadcast
timeout and, unless either contract's lock time has passed when it fails the match, books
`NoRedeemAsMaker` against the maker (DEX
[`server/swap/swap.go:1223-1237`][dex:server/swap/swap.go:1223-1237],
[`:1046-1049`][dex:server/swap/swap.go:1046-1049]). So the strike lands whenever the taker's swap
confirms between the margin's start and one broadcast timeout before the taker's lock time, a timing
the taker can bring about at no cost to its own score: the taker gets no strike. The taker's redeem
is unchanged ([`trade.go:1683-1684`][dex:client/core/trade.go:1683-1684]): by then the maker holds
the taker's coins, so the taker must redeem whatever the time.

This edits an upstream-owned file; the change applies to every asset, not to VAR alone.

**Tests**, in `client/core`:

- **`TestMakerRedeemMargin`**, at the 8-hour taker lock time. A maker's match whose taker
  contract has its lock time 59 minutes ahead of the clock must not be redeemable and must be
  revoked; at 61 minutes it must be redeemable. A taker's match in `MakerRedeemed` with the
  maker's lock time 1 minute ahead must still be redeemable, and on a fresh match a taker's swap
  against a maker's contract the wallet reports 59 minutes from its lock time must still be
  swappable.

**Done when** this test passes and the existing `client/core` tests still do, with their mock's
default contract lock time moved past the margin.

## Step 5. Trading in Skarb, `skarb-wallet`, with fixes here in `client/core` and `dex`

Items 11 (the order case), 13, 14 and 15, the parts that live in Skarb's code. Skarb embeds DEX core
from this repository: its `go.mod` replaces `decred.org/dcrdex` with this repository at a pinned
commit past steps 3 and 4 and this step's fixes. It hands its trading wallet to step 3's type
through that step's exported function. BTC and LTC use DCRDEX's native SPV wallets.

- **Turning trading on.** The user picks one Skarb wallet. Skarb creates a dedicated trading account
  in it, gives that account its own passphrase, equal to the wallet's spending passphrase (WAL
  [`wallet/wallet.go:2400`][wallet:wallet/wallet.go:2400]), and requires a startup passphrase, not a
  PIN. A whole-wallet unlock does not unlock an account with its own passphrase
  ([`wallet/udb/addressmanager.go:1566-1574`][wallet:wallet/udb/addressmanager.go:1566-1574]), so
  for its own sends from the trading account Skarb also unlocks that account. The user funds the
  trading account by an ordinary transaction from within that wallet, so its staking is untouched.
  Skarb's lock after a send locks every account, the trading account included, and core unlocks it
  again before each swap, redeem and refund
  ([`client/core/wallet.go:151`][dex:client/core/wallet.go:151]). Turning trading on is refused
  while core is initialized, except with the wallet whose seed core was initialized from, and the
  refusal offers resetting the trading data as its way out: during turn-on progress the reset is
  refused with the wait line first (below); otherwise it runs only after core's `Login` returns
  without error, a failed one refusing it with the error, and then runs its own checks below
  (accepted limit: a startup passphrase that no longer opens core's database leaves trading on that
  network stuck, since a reset with no login would skip the bond check); otherwise Skarb calls
  `InitializeClient` with the seed derived below (DEX
  [`client/core/core.go:4442`][dex:client/core/core.go:4442]). The call is the same for a new wallet
  and a restored one, so a restore into a fresh profile starts DEX init the same way. A turn-on cut
  short between core's initialization and its VAR wallet resumes on the next turn-on: trading is on
  from when core's VAR wallet is created, not from `InitializeClient`. A turn-on that finds core
  initialized from the same wallet's seed logs in with the startup passphrase and creates the VAR
  wallet with the spending passphrase the dialog already asks for (the DEX app seed is derived from
  the wallet seed, so it is the same); for another wallet, it is refused as above.
- **The DEX app seed.** A 15-word DEX mnemonic (DEX
  [`client/mnemonic/seed.go:94`][dex:client/mnemonic/seed.go:94]):
  - its 18 bytes of entropy are the first 18 bytes of HMAC-SHA256, keyed with the ASCII string
    `Skarb DEX app seed v1`, of the trading wallet's seed bytes. Those bytes come from the
    mnemonic Skarb stores encrypted with the spending passphrase for both created and restored
    wallets (SKARB
    [`libwallet/assets/wallet/wallet_shared.go:380`][skarb:libwallet/assets/wallet/wallet_shared.go:380],
    [`:511`][skarb:libwallet/assets/wallet/wallet_shared.go:511]), decoded by Skarb's own
    `DecodeSeedMnemonic` for the wallet's seed type
    ([`libwallet/assets/wallet/wallet_utils.go:227`][skarb:libwallet/assets/wallet/wallet_utils.go:227]):
    12 or 24 words are BIP39, 33 words are the PGP word list. For stored words, the seed type is
    read from the word count;
  - its birthday is 2026-12-01, no later than the first Skarb release that offers trading, so the
    native BTC and LTC wallets rescan from that day after a restore. A hex DEX seed would carry no
    birthday ([`client/core/core.go:4504-4519`][dex:client/core/core.go:4504-4519]), and those
    wallets would rescan from DCRDEX's default birthday, 2021-06-02
    ([`client/asset/btc/btc.go:139-140`][dex:client/asset/btc/btc.go:139-140]);
  - a wallet with no stored mnemonic (watch-only, or one whose mnemonic an older version
    deleted after backup) cannot be the trading wallet;
  - a wallet restored from a hex seed can. Skarb's backup page shows the seed as hex by default
    ([`ui/page/seedbackup/save_seed.go:126-127`][skarb:ui/page/seedbackup/save_seed.go:126-127]),
    and the stored wallet record has no seed type field
    ([`libwallet/assets/wallet/wallet_shared.go:21-64`][skarb:libwallet/assets/wallet/wallet_shared.go:21-64]).
    A hex restore converts the hex to words of the seed type chosen at the restore and stores the
    words. At turn-on, a wallet that still stores hex gets its type by deriving the default
    account's xpubs from the hex under each seed type and matching them with this wallet's own
    (`AccountXPubMatches`, the check
    [`libwallet/dcr.go:128-166`][skarb:libwallet/dcr.go:128-166] runs for one given type), the
    DEX seed is derived from it in that type, in memory, the stored hex staying as it is, and
    turn-on goes on. No type matching is an error path
    with no screen text. That only one of BIP39 and the PGP word list can match is read from the
    key derivation, not run; for a hex, the 12- and 24-word types decode alike.
- **The network.** Core runs on the network Skarb runs on (Mainnet is `dex.Mainnet`, Testnet
  `dex.Testnet`), and its database, with the native BTC and LTC wallets' data, lives under Skarb's
  per-network root (SKARB
  [`libwallet/assets_manager.go:104-137`][skarb:libwallet/assets_manager.go:104-137]), so turning
  trading on, the VARDEX account, its bonds and the startup passphrase are each per network.
  VARDEX's address and TLS certificate for each network are set by this project. The certificate
  is in the fork's `CertStore`, keyed by the address, next to upstream's servers (upstream's: DEX
  [`client/core/certs.go:45-55`][dex:client/core/certs.go:45-55]): testnet's is
  `vardex.testnet.monetarium.online:7232`; mainnet has none yet. On a network with no VARDEX
  server there is no trading: no Trading group, and "Trade with this wallet" says trading is not
  available on that network. Bond and lock-time figures in screen texts come from the network's
  parameters, and this plan quotes mainnet's: on testnet a bond expires after 3 hours, not 30 days
  ([`dex/asset.go:22-23`][dex:dex/asset.go:22-23], [`:83-92`][dex:dex/asset.go:83-92]), and with the
  `dex` fix below the swap lock times are 4 hours for the taker and 10 for the maker, not 8 and 20,
  so step 4's maker redeem margin is 30 minutes.
- **DEX login at start.** With trading on, Skarb's startup passphrase is the DEX app password: the
  one prompt at start also calls `Login`, and Skarb opens its wallet pages only after it returns
  without error or the user continues without trading. Until then Skarb shows a progress state with
  the stage core reports ([`client/core/core.go:4614`][dex:client/core/core.go:4614],
  [`client/core/core.go:4666-4670`][dex:client/core/core.go:4666-4670]). A failed login offers a
  retry and continuing without trading: the wallet pages then open with core stopped for the
  session, sends and tickets from the trading account are refused for the session, so no order's
  funding coins are spent before core locks them again, and a line says swaps and bond refunds wait
  until trading starts. Removing the startup passphrase is refused while core is initialized, not
  only once trading counts as on; changing it calls `ChangeAppPass`
  ([`client/core/core.go:3493`][dex:client/core/core.go:3493]).
- **Spending passphrase.** A change of the spending passphrase of a wallet with a trading account
  also sets that account's passphrase to the new one, trading on or off, and, while core's VAR
  wallet is that account, calls `SetWalletPassword` for VAR
  ([`client/core/core.go:3912`][dex:client/core/core.go:3912]), with the startup passphrase asked in
  a prompt of its own. The change is refused while a turn-on runs, with "Wait for turning trading on
  to finish." Skarb then locks the trading account and calls core's `OpenWallet` for VAR
  ([`client/core/core.go:3414`][dex:client/core/core.go:3414]): `SetWalletPassword` replaces the
  stored password but does not cache the new one; core unlocks with its cached copy before each
  swap, redeem and refund ([`client/core/wallet.go:151-186`][dex:client/core/wallet.go:151-186]),
  and with the account locked `OpenWallet` decrypts and caches the new one
  ([`:126-137`][dex:client/core/wallet.go:126-137]). Without the `OpenWallet` call, a match in
  flight fails its next swap once Skarb locks the account. If `OpenWallet` fails, Skarb keeps the
  change and logs the error. If the trading account's passphrase or `SetWalletPassword` fails, Skarb
  restores the wallet as it was before the change: its spending passphrase, the trading account's
  passphrase, its stored mnemonic encrypted under the old one, and its passphrase type, from copies
  of both passphrases kept for the purpose. If the passphrase change itself hits a database error,
  it restores the wallet's passphrase, mnemonic and type on its own, or, if that fails, the wallet
  stays on the new passphrase and keeps the matching mnemonic and type in memory, unsaved (SKARB
  [`libwallet/assets/wallet/wallet_shared.go:756-776`][skarb:libwallet/assets/wallet/wallet_shared.go:756-776]).
- **A send's coins.** From the build inside Skarb's `Broadcast` of a send from the trading
  account until it is published or fails, Skarb locks its inputs, so a DEX funding call in
  between cannot select them. At that build Skarb also checks the coins the user picked, and
  refuses the send if any is locked.
- **A send's amount.** While trading is on, a VAR send from the trading account is refused unless
  core's available VAR covers its amount and fee together (`AssetBalance`, DEX
  [`client/core/core.go:7173`][dex:client/core/core.go:7173]), which leaves out what the VAR driver
  holds back for the next bond
  ([`client/asset/mon/mon.go:1245-1261`][dex:client/asset/mon/mon.go:1245-1261]). A larger send is
  refused, naming the available amount: spent, those funds would leave the next renewal unposted,
  with only a log line ([`client/core/bond.go:695`][dex:client/core/bond.go:695]), and the account
  at tier 0 once its bond expires. Core sets that reserve only once it holds the server's bond
  config ([`client/core/bond.go:193-197`][dex:client/core/bond.go:193-197]), and on its next bond
  pass (every 20 s), so with renewal on and VAR the account's configured bond asset
  (`Exchange.Auth.BondAssetID`), until core's VAR balance reports a bond reserve (`BondReserves` or
  `ReservesDeficit`), and unless the VARDEX account is disabled, a VAR send from the trading account
  is refused, naming that. While Skarb holds a VARDEX account and core has no server config (since
  Skarb started the server has been out of reach, or core refused its config), `Exchange.Auth` is
  empty ([`client/core/core.go:479-489`][dex:client/core/core.go:479-489]), so Skarb cannot tell
  whether a reserve is needed: a VAR send from the trading account is then refused whatever renewal
  is, naming the cause, until core has the server's config or the VARDEX account is disabled. Core's
  reserve pass also stopped, where it meant to skip, at the first wallet that can bond but is no
  bond asset ([`:226-229`][dex:client/core/bond.go:226-229]), so VAR's reserve could go unset; the
  first fix here makes it skip that wallet.
- **No fiat rate sources.** Without the second fix here, core turns on every rate source not stored
  as off and fetches from them at start (DEX
  [`client/core/core.go:1732-1748`][dex:client/core/core.go:1732-1748]), so the first turn-on would
  query them before Skarb could turn them off. The fix adds a core `Config` field, `NoRateSources`,
  that starts core with none; Skarb always sets it. The trading screens' USD values come from
  Skarb's own rate source ([`screens.md`](screens.md) step 4).
- **Testnet lock times.** Every test network took its lock times from linker flags, else mainnet's 8
  and 20 hours (DEX [`dex/asset.go:27-60`][dex:dex/asset.go:27-60],
  [`:62-80`][dex:dex/asset.go:62-80]). A fix here in package `dex` makes `dex.Testnet`'s 4 hours for
  the taker and 10 for the maker, mainnet's ratio, as constants (regtest and simnet keep the linker
  flags, which the simnet harness sets), so client and server builds cannot disagree; mainnet keeps
  8 and 20 hours, and the bond expiry and the server's broadcast timeout stay as they are. This
  edits an upstream-owned file.
- **No tickets from the trading account.** While trading is on, Skarb's ticket purchase and its
  ticket buyer refuse the trading account (SKARB
  [`libwallet/assets/dcr/ticket.go:161`][skarb:libwallet/assets/dcr/ticket.go:161],
  [`:638`][skarb:libwallet/assets/dcr/ticket.go:638]).
- **Delete, reset and switch.** Deleting the trading wallet and switching it each reset the DEX
  data, so core is next initialized from the new trading wallet's seed. A trading wallet that failed
  to open is removed without a reset: trading goes off, core's data stays, and turning trading on
  with that wallet restored from its seed resumes with it. Deleting, resetting and switching are
  refused while an order or a match is active, bond renewal is on, a bond is unrefunded (one
  broadcast and not yet stored by the server included) or a BTC or LTC balance (available, immature
  and locked together, less the bond reserve) is above zero and core's estimate for one send of all
  of it, with the fee taken from it (`EstimateSendTxFee`, DEX
  [`client/core/core.go:5559`][dex:client/core/core.go:5559]), returns anything other than its dust
  error ([`client/asset/btc/btc.go:5081-5082`][dex:client/asset/btc/btc.go:5081-5082]). That error
  comes when what is left after the fee Withdraw charges is below the network's dust rule, and the
  fee follows the current fee rate, so the same balance can block at a low rate and at a high one
  only add the dust line to the confirm. The refusal names each blocker and its way out: an active
  match, wait for it to finish; bonds, turn renewal off, and the last one can refund once its lock
  time passes on its chain, the date the refusal shows. On mainnet that is up to about 60 days after
  the bond was posted: a new bond locks for twice the server's bond expiry (30 days, DEX
  [`dex/asset.go:22`][dex:dex/asset.go:22]) plus buffers
  ([`client/core/bond.go:159-160`][dex:client/core/bond.go:159-160]). Core refunds it at its first
  check after that, while Skarb runs logged in and core has the server's config. If trading is on
  and core has had none since Skarb started, the refusal names a second way out: disable the
  account, which core allows with unspent bonds when no order is active
  ([`client/core/account.go:69-78`][dex:client/core/account.go:69-78]); core then refunds its bonds
  after their lock times without the server
  ([`client/core/bond.go:724-743`][dex:client/core/bond.go:724-743]). A BTC or LTC balance: send it
  out. From turn-on until discovery returns (step 7), deleting, resetting and switching are also
  refused with "Wait for turning trading on to finish." (the reset button is not shown then; the
  refusal covers any other path to a reset, the reset the turn-on refusal offers included, checked
  before that reset's login: the wait line shows in place of the reset offer, with no passphrase
  asked and no `Login` called until discovery returns; when a start finishes a turn-on cut short,
  the reset button shows, and the refusal comes after the startup passphrase, before `Login`, as
  "Wait for the trading wallets to finish syncing."): until then core has not found the server's
  bonds, and until the syncs of the BTC and LTC wallets it created finish it does not have their
  balances. After that, a BTC or LTC wallet behind its chain refuses them with that second line:
  alone with trading on, among the blockers with trading off, where core then runs on, logged out,
  to sync it. In a session continued without trading they are refused, since core cannot be asked.
  Known limit: a BTC or LTC sync that never finishes keeps deleting, resetting and switching
  refused. Otherwise deleting, resetting and switching go ahead on a confirm that says "This deletes
  this computer's trading data: order history and the BTC and LTC wallets' history."; for each coin
  with a remainder too small to send, the confirm also has a line saying only the old trading
  wallet's seed recovers it, and for a BTC or LTC wallet that did not open, one that its balance
  could not be read.
- **Bond renewal.** Skarb has a control that turns bond renewal off, setting the target tier to
  0 ([`client/core/bond.go:1137`][dex:client/core/bond.go:1137]); core then posts no new bond,
  and the ones posted refund after their lock times, on the same conditions.
- **Wallet unlock after login.** At each app start with trading on, once `Login` has returned (at
  turn-on, creating the wallets in core already unlocks them), Skarb unlocks each of the VAR, BTC
  and LTC trading wallets core holds (`OpenWallet`, DEX
  [`client/core/core.go:3414`][dex:client/core/core.go:3414]). `Login` unlocks only the current bond
  asset's wallet, and only on an enabled account with a target tier set
  ([`client/core/core.go:5234-5252`][dex:client/core/core.go:5234-5252]), and a refund needs that
  wallet unlocked ([`client/core/bond.go:523-527`][dex:client/core/bond.go:523-527]). Without this,
  a bond in another asset, on a disabled account, or with the target tier at 0 (renewal off) is not
  refunded after a restart. If an unlock fails, Skarb treats it as a failed `Login`: it shows the
  error with the same retry and continuing without trading; a BTC or LTC wallet that does not
  connect is left closed instead, and trading runs without it.
- **User-facing text:** trade from one install at a time; a lost DEX database loses swaps in flight,
  and after a restore from the seed a bond with less than ~30 days left until its refund date when
  trading is turned on, or one sent and not yet stored by the server, is not found, and its coins
  are lost; keep the computer on with Skarb running until swaps complete. The same text also says
  that, once trading is turned on, the BTC and LTC wallets first sync from the network, which takes
  time and disk space; it names no time or disk figure.
- **Known limit: LTC on testnet.** The native LTC wallet does not sync on Litecoin's testnet4, for
  two causes found in debug-level runs on 2026-11-28. First, the testnet4 nodes close inbound
  connections: a client that only completed the handshake and answered pings was closed by each of
  the five peers the `dnsseed-testnet.thrasher.io` seed returned, 50 connections of 50, within 0.4
  to 13 seconds, while the same client kept 4 of 5 mainnet peers for a whole 150-second run. That
  the nodes evict the newest peer because their inbound slots are full is inferred from Litecoin
  Core's eviction code, not seen on the nodes. Second, the wallet's SPV library then stalls until
  the wallet restarts: neutrino, in `dcrlabs/ltcwallet`'s copy, reports a peer's end from its own
  goroutine, so a peer that dies right after the handshake can be torn down before it is registered;
  `handleNewPeerMsg` then registers it and makes it the sync peer, which is never cleared, and
  `startSync` returns early from then on, so, while the wallet is behind, no headers are requested
  whatever peers connect (read in the code and seen in the runs). A guard in `handleNewPeerMsg` that
  skips a peer already disconnected would stop the stall but not the drops; it is proposed
  upstream as `dcrlabs/ltcwallet` PR #12 (from `edshav/ltcwallet`, head `f38a34d`, open), with no
  fork or replace of that dependency here. The seven peers DCRDEX hardcodes for testnet4 are
  unreachable (DEX [`client/asset/ltc/spv.go:61-70`][dex:client/asset/ltc/spv.go:61-70]), which is
  not a cause, since DNS seeding gives reachable peers. The testnet trial runs VAR/BTC only
  (decided 2026-11-29); BTC syncs on testnet3.
- **Known limit: a stalled BTC sync.** The native BTC wallet uses `lightninglabs/neutrino`, whose
  `handleNewPeerMsg`, `startSync` and per-peer done handler are the same, so a peer that dies right
  after the handshake can stall that wallet's sync while it is behind (a first sync or a catch-up
  after Skarb was off), until Skarb restarts; once it is current, other peers are still asked for
  headers (read in the code, not seen on BTC). It is fixed on neutrino's master (`8334ad3`) and in
  no release yet: before the Skarb release that offers trading, check for a neutrino release that
  contains it, and bump this repository's pin to it if there is one ("Order and dependencies"). This
  plan's tests run on simnet, and the testnet run in step 1 carries no DEX code, so none of them is
  affected.

**Tests**, in `skarb-wallet`, those that trade against this repository's VAR, BTC, LTC and
`dcrdex` simnet harnesses:

- **Item 11, order.** The trading wallet receives a transaction with an expiry; an order placed
  within coinbase maturity is not funded from its output: it is funded from other coins or
  refused.
- **Item 14, `TestDEXAppSeedVector`.** For each seed type (12, 24 and 33 words), a fixed
  trading-wallet seed gives a fixed DEX mnemonic, written in the test. A wallet restored from that
  seed's hex stores its words; one that still stores the hex gets its seed type from the xpub
  match and still stores the hex afterwards, and each gives the same DEX mnemonic.
- **Item 13.** An order booked, Skarb restarted: Skarb opens no wallet page until `Login` has
  returned without error or the user has chosen to continue without trading. A ticket purchase from
  the trading account is refused, by hand and by the ticket buyer. A DEX `FundOrder` between a
  send's build and its publish selects none of the send's inputs. A send whose picked coin a
  `FundOrder` locked after the coin list was shown is refused.
- **Item 14.** Delete, reset and switch, each tried with an active match, with an unrefunded bond,
  with a bond broadcast and not yet confirmed, and with a BTC or LTC balance just large enough for
  core's estimate of one send of all of it to return a fee: each is refused, naming that blocker and
  its way out (for a bond, its refund date: its lock time). With bond renewal turned off, core posts
  no new bond; Skarb is restarted before the last bond's lock time, the bond refunds after it with
  the target tier at 0, and the refusal for it lifts. With a bond unrefunded and Skarb started while
  the server is stopped, the refusal names disabling the account; once it is disabled, the bond
  refunds after its lock time passes on chain, the server still stopped. If it does not, the outcome
  goes to the client before this step changes. With a balance for which that estimate returns its
  dust error, and nothing else: each confirm names the remainder, then goes ahead. With none of
  them: each goes ahead on its confirm, which names the trading data it deletes, and turning trading
  on with another wallet then initializes core from that wallet's seed. Turning trading on while
  core is initialized is refused, offering the reset as its way out, unless it is with the wallet
  whose seed core was initialized from, and the reset with a wrong startup passphrase is refused
  with the login's error. During turn-on, before discovery returns, delete, reset and switch are
  each refused with their wait line. The cases with a bond (the refusal, renewal off, the disabled
  account's refund) each run three times, with a VAR, a BTC and an LTC bond the test posts through
  core; with a BTC or LTC bond the refusal names the bond among its blockers. Core refunds a BTC or
  LTC bond only once the median time of its chain's recent blocks passes the lock time, so these
  tests mine a block on that chain every 15 s until then, as in the measured run below.
- **Trading account sends.** A send from the trading account within core's available VAR succeeds
  with the account locked. After Skarb's lock following that send has run, a swap, a redeem and a
  refund from the account each succeed. With VAR the configured bond asset and renewal on, a send of
  more than core's available VAR from the trading account is refused; a send of all of it, the fee
  taken from the amount, succeeds, and the next renewal posts its bond. With the server stopped
  since Skarb started, a VAR send from the trading account is refused, naming the cause; once core
  reaches the server and its VAR balance reports a bond reserve, the capped send succeeds.
- **Item 15, passphrases.** Removing the startup passphrase while core is initialized is refused.
  After changing it, Skarb's next start logs in to the DEX with the new one. After changing the
  trading wallet's spending passphrase and locking the wallet: an order, a login and Skarb's unlock
  after it, and a swap, redeem and refund each succeed. A spending-passphrase change given a wrong
  startup passphrase leaves the wallet as it was: the old spending and trading-account passphrases,
  and the stored mnemonic opening with the old one. An order matched before a spending-passphrase
  change: after the change, then a lock of the trading account as after a send, its swap succeeds.

**Its fixes' tests**, each failing on the code before its fix:

- **`TestBondReservesEachAsset`**, in `client/core`'s mock rig. With VAR the bond asset and a BTC
  wallet that can bond but is no bond asset, every one of 100 bond passes sets VAR's reserve.
- **`TestNoRateSourcesAtStart`**, in `client/core`'s mock rig. A core started with the new `Config`
  field set makes no rate request at start.
- **`TestTestnetLockTimes`**, in `dex`. `LockTimeTaker` and `LockTimeMaker` return 4 and 10 hours
  for `dex.Testnet`, and 8 and 20 hours for `dex.Mainnet`.

**Done when** these tests and the fixes' tests pass.

**Measured** on 2026-11-24, before this step was built: the native BTC and LTC wallets inside Skarb.
Skarb `3e8790c`, this repository at `22e8b260`, `monetarium-wallet` `2c5d237e` in place of the
vendored copy (as step 2 did, here at wallet main rather than step 1's tag), node modules
`v1.3.14`. The simnet runs used this repository's BTC, LTC and `dcrdex` harnesses, on Bitcoin Core
v29.5.0 and Litecoin Core v0.21.4. The sync, restore and bond runs used a throwaway main in Skarb's
module that imports the same packages and calls core's `InitializeClient`, `Login` and
`CreateWallet` with the native wallet type, from a fresh seed, except the restore, which used the
first core's.

- **Build:** Skarb's app binary builds on macOS with `client/core`, `client/asset/btc` and
  `client/asset/ltc` linked in, through two temporary `go.mod` replaces: this repository and the
  wallet commit above. No dependency conflicted. btcwallet, ltcwallet and neutrino came in without
  changing Gio, and of the modules Skarb already required, only the node modules and the wallet
  moved. The combined module graph requires `lib/pq` 1.10.9; Skarb's existing replace keeps 1.10.4,
  and the build passes with it.
- **Sync:**

  | Chain | Result | Time | Disk |
  | --- | --- | --- | --- |
  | BTC testnet3 | synced, up to 8 peers | 34 min | 1.3 GB |
  | BTC mainnet | 73% of headers when stopped, 7 peers | 3 min run | 160 MB at stop |
  | LTC mainnet | synced, 8 peers | 40 min | 728 MB |
  | LTC testnet4 | stalled: 14 000 of 5 060 742 headers in 34 min; 2 000 in a 6 min rerun | — | — |

  LTC testnet4 is the known limit above. Closing a wallet right after its sync finished was slow
  both times it was tried: 6 min 7 s for LTC mainnet, and BTC testnet3 had not closed after 41 s
  when the run was stopped by force. Two mainnet runs stopped mid-sync, a 12 min LTC run and the 3
  min BTC run, closed in under a second, as did the simnet ones. The measurement after step 6 timed
  Skarb's quit.
- **Restore, simnet:** a second core, restored from the first one's app seed into a fresh
  database, created the BTC and LTC wallets and showed the first one's balances within 13 s:
  2 BTC and 2.98998446 LTC. That LTC figure includes the change of an LTC bond the first core had
  posted. Simnet blocks are minutes old, so the run shows the seed recovering the wallets'
  deposits and change, not the birthday the plan fixes.
- **LTC bond, simnet:** a 0.01 LTC bond was posted to the `dcrdex` harness, confirmed, expired on
  the server and was refunded by core 92 s after its lock time, for 0.00999174 LTC. The refund
  transaction spends the bond output and was mined on the LTC chain. Core sent it once blocks
  mined every 15 s had moved the chain's median time past the lock time.
- **Not checked then:** Skarb's app running with core in it; Skarb's tests against the wallet
  commit; a restore with a real birthday on testnet or mainnet; a BTC bond through the native
  wallet; `DiscoverAccount` after a restore; builds for Windows, Linux and mobile; BTC mainnet
  to the end of its sync.

## Step 6. Skarb stays up while a swap needs it, `skarb-wallet`

Item 15's guards.

- **Quit warning.** Skarb's inherited quit check warned only for a signal, never for a closed
  window, and was stubbed off before this step (SKARB
  [`ui/window.go:266-269`][skarb:ui/window.go:266-269]). Gio, Skarb's UI toolkit, reports a closed
  window only after the window is gone, so the close cannot be held. With an active match Skarb then
  keeps core running and opens a new window with the warning (which swap, until its redeem deadline,
  and, while the user's own swap or redeem is still due, that quitting can fail the match and draw a
  strike once the server's broadcast timeout passes, DEX
  [`server/swap/swap.go:1128-1131`][dex:server/swap/swap.go:1128-1131],
  [`:1156-1161`][dex:server/swap/swap.go:1156-1161],
  [`:1230-1236`][dex:server/swap/swap.go:1230-1236]; the warning shows no time for it, since core
  does not export that timeout); it quits only once the user confirms. A signal shows the same
  warning before anything stops. On macOS, Gio's app menu quits (Cmd+Q) with no event to Skarb, so
  Skarb carries a Gio patch that asks it before the app terminates, vendored as it already vendors
  Gio's `cpu` and `shader` modules.
- **Sync off.** Turning off the trading wallet's sync with an active match shows the same
  warning and waits for confirmation. A start with an active match and that sync off shows it too,
  with "Swaps do not progress while sync is off." and the buttons "Keep sync off" and "Turn sync
  on".
- **Network switch.** Skarb's switch between Mainnet and Testnet (SKARB
  [`ui/page/settings/app_settings_page.go:893-915`][skarb:ui/page/settings/app_settings_page.go:893-915])
  builds the new `AssetsManager` and saves the new network
  ([`ui/load/appinfo.go:150-158`][skarb:ui/load/appinfo.go:150-158]) before it shuts the current one
  down ([`ui/load/appinfo.go:209`][skarb:ui/load/appinfo.go:209]). With an active match it shows the
  same warning before that build, with the line "Swaps on [current network] do not progress while
  Skarb is on [new network]." and the buttons "Keep network" and "Switch anyway". The old network's
  core and step 3's hand-over stop fully before the new network's core starts, and the hand-over is
  one package-level value (DEX
  [`client/asset/mon/hostwallet.go:31-39`][dex:client/asset/mon/hostwallet.go:31-39]).
- **Idle-sleep inhibitor.** While any match is active, Skarb holds the operating system's idle-sleep
  inhibitor: a power assertion on macOS, a power request (`PowerSetRequest`) on Windows, the desktop
  portal's `Inhibit` on Linux, for suspend only. It releases it after the last match ends. If the
  call fails at runtime, as on a Linux desktop with no portal, trading stays on, Skarb writes the
  system's error to its log and shows a persistent banner on the Trading group's pages: "Skarb
  cannot keep this computer awake. Turn off sleep in your system settings until your swaps
  complete." Idle sleep then is one of item 15's accepted risks. Known limit: on battery, a Windows
  computer with Modern Standby ends the request 5 minutes after its sleep timeout, with no error, so
  no banner shows.
- **Desktop only.** The DEX code builds only without the `android` and `ios` tags, so a mobile
  build has no trading.

**Tests**, in `skarb-wallet`:

- **Quit, sync off and network switch.** With an active match, a window close, Cmd+Q on macOS, a
  signal, sync off and a network switch each show the swap and its redeem deadline and wait for
  confirmation, and while the user's swap or redeem is still due, that quitting can fail the match
  and draw a strike; core keeps running until then. With no active match, each goes ahead as it does
  today. After a network switch, the old network's core has stopped before the new network's core
  starts.
- **Inhibitor.** With an active match the computer stays awake past its idle-sleep timeout, and the
  inhibitor shows in the system's list on macOS and Windows (`pmset -g assertions`,
  `powercfg /requests` from an elevated prompt), and it is gone after the last match ends; on Linux,
  where no list shows the portal's, a test bus stands in for the portal. A forced inhibitor failure
  shows the banner and leaves trading on.
- **Mobile.** `GOOS=android` and `GOOS=ios` dependency lists of Skarb's main package contain no
  `decred.org/dcrdex/client/core`.

**Done when** these tests pass on macOS, Windows and Linux.

**Quit time, measured** on 2026-12-16, on macOS, with mainnet BTC and LTC wallets, the simnet server
in place of a mainnet one, trading on and no active match: Skarb exited 5.9 s after a quit signal,
in a relaunch on data synced before, 28 s after LTC, the later of the two wallets, caught up.
Closing the LTC wallet took 4.5 s of it, the BTC wallet 0.17 s. A quit during LTC's first sync had
not finished after 90 minutes: closing the wallet waited for its rescan, which the BTC and LTC
drivers here now end first. A quit during a first sync has not been timed since.

## Step 7. Restore from the trading wallet's seed, `skarb-wallet`, with a `client/core` fix here

Item 14's restore case, against simnet harnesses: this repository's VAR, BTC, LTC and `dcrdex`
harnesses. A Skarb profile trades, holds a bond the server still reports and BTC and LTC balances,
and is then closed and restored from the trading wallet's seed into a fresh profile. A fresh profile
has no DEX account, so the server's bonds are found by account discovery (`DiscoverAccount`), not by
`Login`. Each time trading is turned on, a restore included, Skarb hands the VAR trading wallet to
step 3's type, starts core, reads the VARDEX server's config, runs `InitializeClient` (a turn-on
resumed after it, step 5, skips it) and `Login`, creates the VAR wallet in core, stores a view-only
record of the server, creates the native wallets of only the coins the network's VARDEX server lists
(BTC, LTC or both), syncs them and the VAR wallet, and only then runs discovery: core needs a
connected wallet for a bond's coin, and the bond keys `Login` derives. So a server with VAR/BTC
alone needs no LTC sync, and turn-on finishes on testnet although LTC does not sync on testnet4
(step 5's known limit). Discovery runs on every turn-on because Skarb cannot tell whether a seed
already had a DEX account. A wallet that does not hold the bond's transaction walks back from its
tip until a day before a bond with core's default lock time was posted, about 61 days before the
lock time on mainnet (DEX [`client/core/core.go:6710-6713`][dex:client/core/core.go:6710-6713]).
Until discovery returns, the turn-on's progress shows a restoring state, not a frozen window; a
start that finishes a turn-on shows none. A failed discovery is tried again every 30 s, and a start
with trading on finishes a turn-on cut short, discovery included. **Known limit:** discovery waits
for the syncs, so a stalled BTC or LTC sync holds it back, and a bond whose last report by the
server passes meanwhile is lost, as one with less than ~30 days left until its refund date is (step
5's user-facing text); the progress of a turn-on shows each of those wallets' sync, so a stalled one
shows there.

Before the fix here, core's discovery kept none of the on-chain bonds the server reports on a fresh
profile: `findBond` saved each to the DB before the restored account was there, failed and dropped
it (DEX [`client/core/core.go:6747-6751`][dex:client/core/core.go:6747-6751]), and `discoverAccount`
then saved the account with no bonds ([`:4301-4306`][dex:client/core/core.go:4301-4306]). The bond
came back only on a later connect, while the server still reported it. The fix in this repository's
`client/core` keeps such a bond in the account, so `discoverAccount` saves it, and Skarb pins a
commit with the fix. **Its test**, `TestDiscoveryKeepsBond`, in `client/core` against the VAR, BTC,
LTC and `dcrdex` harnesses: a second core, restored from the first one's seed into a fresh DB, runs
`DiscoverAccount` once, and core's DB then holds the server's bond under the restored account, with
the key index the first core posted it under, with no reconnect. It fails on the code before the
fix. A unit test, `TestDiscoverySkippedKeyBond`, in core's mock rig, checks that a bond found under
an account key index that discovery then skips (a suspended account's) is not kept when core's DB
has no record of the server: on the harnesses an account is suspended only once its penalties reach
its bonded tier. In Skarb core has that record, so it keeps such a bond too (invariants.md item 14).
Discovery leaves the restored account's target tier at 0, so Skarb, if core held no account before,
then sets the target tier to what a first bond sets, in the found bond's coin (`UpdateBondOptions`,
DEX [`client/core/bond.go:1137`][dex:client/core/bond.go:1137]), in at most one attempt. Core
refuses a raised tier the coin's wallet has no funds for
([`:1308-1310`][dex:client/core/bond.go:1308-1310]). So with a VAR bond it succeeds only if the
trading account, empty when the turn-on creates it as a new account, has been funded by then, and
with a BTC or LTC bond only if that wallet has found its coins by then. Unless it succeeds, renewal
stays off (a failure is logged): the bond is kept and refunds after its lock time, and the user
turns renewal on in that coin once its wallet holds the funds.

**Tests:**

- The bond is in core's account right after discovery, before any restart; Skarb is then
  restarted before its lock time, and the bond refunds after it; the BTC and LTC balances show.
  Discovery starts in the first quarter of the bond's life on the server, from its posting to
  its expiry (its lock time minus the server's bond expiry).
- **A bond late in its life.** Discovery starts in the last quarter of that life (on simnet,
  where it lasts about 415 seconds, under 100 seconds before the expiry); the bond is in core's
  account right after discovery and, after a restart before its lock time, refunds after it.
- **A bond not yet stored by the server.** A first bond is broadcast and the old profile closed
  before the bond's first confirmation; once the bond has the server's bond confirmations, the
  profile is restored: discovery finds no account for the seed, and the server holds no such
  bond (a record of item 14's accepted risk; it guards no code, so it is not seen failing
  first).

The tests each run three times, a restore each, with a VAR, a BTC and an LTC bond, and so does
`TestDiscoveryKeepsBond`. As in step 5, core refunds a BTC or LTC bond only once its chain's median
time passes the lock time, so the tests mine a block on that chain every 15 s until then.

**Done when** `TestDiscoverySkippedKeyBond` passes, and `TestDiscoveryKeepsBond` and these tests
pass in each run.

## Placed, or dropped with a reason

- **A fee bump for a redeem near its deadline: dropped.** Step 4's margin narrows the maker's
  case to a redeem sent before the margin and still unconfirmed when the taker can refund, which
  is one of item 15's accepted risks. A VAR redeem cannot be replaced: the Monetarium node
  refuses a second spend of a contract (invariants item 15). The taker redeems as soon as it
  sees the maker's redeem, so a running Skarb is hours ahead of the maker's 20 hours; Skarb not
  running is item 15's accepted risk.
- **A stale VAR wallet password after a spending-passphrase change:** step 5.
- **Two installs restored from one seed:** an accepted risk, step 5's user-facing text.
- **A bond broadcast but not yet stored by the server at restore:** an accepted risk (item 14),
  tested in step 7.
- **A DEX funding call between a send's coin listing and its publish** (item 13's second gap):
  step 5, by the lock from the send's build and the check of picked coins at that build.
- **PoC items through Skarb's seam:** step 3. Only step 3's named tests are repeated.

## Lot and bond, agreed with the client on 2026-11-26

- **Lot:** 200 VAR. At 100 VAR, the server's minimum VAR/BTC rate at a BTC `maxFeeRate` of 50 would
  be 236 sat per VAR, about $0.14 at BTC $60,000, which refuses orders at $0.10 per VAR; at 200 VAR
  it is 118 sat (about $0.07).
- **Bond:** the user picks the coin; the server's markets config sets 10 VAR, 0.0003 BTC or 0.025
  LTC. The 10 VAR is fixed, not tied to the lot: about $1 at $0.10 per VAR (dex.decred.org's bond is
  0.1 DCR). Each stays at or above its chain's minimum bond, the asset driver's `MinBondSize` at
  that asset's `maxFeeRate` in the server's markets config. At a BTC rate of 50 sat/vB, as on
  dex.decred.org, and the sample config's LTC rate of 20, that is 0.0002235 BTC and 0.0000894 LTC.
  The 0.0003 BTC assumes the server's BTC `maxFeeRate` of 50; a higher rate raises the minimum
  (0.000447 BTC at 100).

## Order and dependencies

- **Step 1** first. Step 1's testnet run of Skarb was done in **step 2**'s PR; step 2's
  release was cut on the tag.
- **Steps 3 and 4** live in this repository and need neither, so they can run alongside steps
  1 and 2.
- **Step 5** needs steps 2, 3 and 4. **Steps 6 and 7** need step 5. Steps 5 and 7 also need their
  fixes, which live in this repository and can run alongside steps 1-4.
- **Skarb Wallet PRs:** the `skarb-wallet` PRs of steps 2, 5, 6 and 7 are written by this
  repository's developers, with their testnet checks; the Skarb developer reviews and approves
  them and cuts the Skarb Wallet releases.
- **The Skarb release that offers trading** needs steps 5-7, plus a check for a neutrino release
  containing `8334ad3` (step 5's BTC known limit); if one exists, the bump lands first: its own PR
  with tests, moving this repository's pin ([`go.mod:58`][dex:go.mod:58]; it may need a btcwallet
  bump); and a check whether `dcrlabs/ltcwallet` PR #12 is merged into its master (step 5's LTC
  known limit; this repository pins ltcwallet by commit, [`go.mod:21`][dex:go.mod:21], and it has no
  release tags): if it is, a bump of that pin to the merged commit lands first, its own PR with
  tests; if not, the LTC stall stays. Skarb follows each bump by its next pin of this repository.
- **Decided 2026-11-29:** a VARDEX testnet server with VAR/BTC only before the mainnet release,
  with no VAR/LTC on testnet (step 5's known limit).

[dex:client/asset/mon/mon.go:284]: https://github.com/monetarium/monetarium-dex/blob/59769704d308499eec5ea4840916a5067f923256/client/asset/mon/mon.go#L284
[dex:client/asset/mon/wallet.go:38]: https://github.com/monetarium/monetarium-dex/blob/59769704d308499eec5ea4840916a5067f923256/client/asset/mon/wallet.go#L38
[dex:client/core/core.go:3493]: https://github.com/monetarium/monetarium-dex/blob/59769704d308499eec5ea4840916a5067f923256/client/core/core.go#L3493
[dex:client/core/core.go:3912]: https://github.com/monetarium/monetarium-dex/blob/59769704d308499eec5ea4840916a5067f923256/client/core/core.go#L3912
[dex:client/core/core.go:3949-3951]: https://github.com/monetarium/monetarium-dex/blob/59769704d308499eec5ea4840916a5067f923256/client/core/core.go#L3949-L3951
[dex:client/core/core.go:4442]: https://github.com/monetarium/monetarium-dex/blob/59769704d308499eec5ea4840916a5067f923256/client/core/core.go#L4442
[dex:client/core/core.go:4504-4519]: https://github.com/monetarium/monetarium-dex/blob/59769704d308499eec5ea4840916a5067f923256/client/core/core.go#L4504-L4519
[dex:client/core/core.go:4614]: https://github.com/monetarium/monetarium-dex/blob/59769704d308499eec5ea4840916a5067f923256/client/core/core.go#L4614
[dex:client/core/core.go:4666-4670]: https://github.com/monetarium/monetarium-dex/blob/59769704d308499eec5ea4840916a5067f923256/client/core/core.go#L4666-L4670
[dex:client/core/core.go:6710-6713]: https://github.com/monetarium/monetarium-dex/blob/59769704d308499eec5ea4840916a5067f923256/client/core/core.go#L6710-L6713
[dex:client/core/trade.go:1644-1650]: https://github.com/monetarium/monetarium-dex/blob/59769704d308499eec5ea4840916a5067f923256/client/core/trade.go#L1644-L1650
[dex:client/core/trade.go:1683-1684]: https://github.com/monetarium/monetarium-dex/blob/59769704d308499eec5ea4840916a5067f923256/client/core/trade.go#L1683-L1684
[dex:client/mnemonic/seed.go:94]: https://github.com/monetarium/monetarium-dex/blob/59769704d308499eec5ea4840916a5067f923256/client/mnemonic/seed.go#L94
[skarb:go.mod:127-132]: https://github.com/monetarium/skarb-wallet/blob/97cac0abbb2bfbcc118f0683dbe68685b18c6443/go.mod#L127-L132
[skarb:libwallet/assets/dcr/ticket.go:161]: https://github.com/monetarium/skarb-wallet/blob/97cac0abbb2bfbcc118f0683dbe68685b18c6443/libwallet/assets/dcr/ticket.go#L161
[skarb:libwallet/assets/dcr/ticket.go:638]: https://github.com/monetarium/skarb-wallet/blob/97cac0abbb2bfbcc118f0683dbe68685b18c6443/libwallet/assets/dcr/ticket.go#L638
[skarb:libwallet/assets/wallet/wallet_shared.go:380]: https://github.com/monetarium/skarb-wallet/blob/97cac0abbb2bfbcc118f0683dbe68685b18c6443/libwallet/assets/wallet/wallet_shared.go#L380
[skarb:libwallet/assets/wallet/wallet_shared.go:511]: https://github.com/monetarium/skarb-wallet/blob/97cac0abbb2bfbcc118f0683dbe68685b18c6443/libwallet/assets/wallet/wallet_shared.go#L511
[skarb:libwallet/phase1_stubs.go:1-6]: https://github.com/monetarium/skarb-wallet/blob/97cac0abbb2bfbcc118f0683dbe68685b18c6443/libwallet/phase1_stubs.go#L1-L6
[skarb:ui/window.go:266-269]: https://github.com/monetarium/skarb-wallet/blob/97cac0abbb2bfbcc118f0683dbe68685b18c6443/ui/window.go#L266-L269
[dex:client/core/trade.go:1159-1164]: https://github.com/monetarium/monetarium-dex/blob/59769704d308499eec5ea4840916a5067f923256/client/core/trade.go#L1159-L1164
[dex:client/core/trade.go:1626-1650]: https://github.com/monetarium/monetarium-dex/blob/59769704d308499eec5ea4840916a5067f923256/client/core/trade.go#L1626-L1650
[dex:server/swap/swap.go:1223-1237]: https://github.com/monetarium/monetarium-dex/blob/59769704d308499eec5ea4840916a5067f923256/server/swap/swap.go#L1223-L1237
[dex:server/swap/swap.go:1046-1049]: https://github.com/monetarium/monetarium-dex/blob/59769704d308499eec5ea4840916a5067f923256/server/swap/swap.go#L1046-L1049
[skarb:libwallet/assets/wallet/wallet_shared.go:756-776]: https://github.com/monetarium/skarb-wallet/blob/58a7a95ce6eeafb1c70e8da030dc5839d19c7fd7/libwallet/assets/wallet/wallet_shared.go#L756-L776
[skarb:libwallet/assets/wallet/wallet_utils.go:227]: https://github.com/monetarium/skarb-wallet/blob/97cac0abbb2bfbcc118f0683dbe68685b18c6443/libwallet/assets/wallet/wallet_utils.go#L227
[dex:client/asset/btc/btc.go:139-140]: https://github.com/monetarium/monetarium-dex/blob/59769704d308499eec5ea4840916a5067f923256/client/asset/btc/btc.go#L139-L140
[dex:client/asset/btc/btc.go:5081-5082]: https://github.com/monetarium/monetarium-dex/blob/02322fb6c5bce63f46d443cac8b5be77d579a330/client/asset/btc/btc.go#L5081-L5082
[dex:client/asset/ltc/spv.go:61-70]: https://github.com/monetarium/monetarium-dex/blob/59769704d308499eec5ea4840916a5067f923256/client/asset/ltc/spv.go#L61-L70
[wallet:wallet/wallet.go:2400]: https://github.com/monetarium/monetarium-wallet/blob/2c5d237e7403ff46684b07327a5d2d2f83afc878/wallet/wallet.go#L2400
[dex:client/core/bond.go:159-160]: https://github.com/monetarium/monetarium-dex/blob/59769704d308499eec5ea4840916a5067f923256/client/core/bond.go#L159-L160
[dex:client/core/bond.go:1137]: https://github.com/monetarium/monetarium-dex/blob/59769704d308499eec5ea4840916a5067f923256/client/core/bond.go#L1137
[dex:client/core/bond.go:1308-1310]: https://github.com/monetarium/monetarium-dex/blob/59769704d308499eec5ea4840916a5067f923256/client/core/bond.go#L1308-L1310
[dex:dex/asset.go:22]: https://github.com/monetarium/monetarium-dex/blob/59769704d308499eec5ea4840916a5067f923256/dex/asset.go#L22
[dex:client/core/account.go:69-78]: https://github.com/monetarium/monetarium-dex/blob/59769704d308499eec5ea4840916a5067f923256/client/core/account.go#L69-L78
[dex:client/core/bond.go:724-743]: https://github.com/monetarium/monetarium-dex/blob/59769704d308499eec5ea4840916a5067f923256/client/core/bond.go#L724-L743
[wallet:p2p/peering.go:1255-1259]: https://github.com/monetarium/monetarium-wallet/blob/2c5d237e7403ff46684b07327a5d2d2f83afc878/p2p/peering.go#L1255-L1259
[wallet:wallet/udb/addressmanager.go:1566-1574]: https://github.com/monetarium/monetarium-wallet/blob/2c5d237e7403ff46684b07327a5d2d2f83afc878/wallet/udb/addressmanager.go#L1566-L1574
[wallet:wallet/udb/addressmanager.go:1614-1617]: https://github.com/monetarium/monetarium-wallet/blob/2c5d237e7403ff46684b07327a5d2d2f83afc878/wallet/udb/addressmanager.go#L1614-L1617
[dex:client/core/wallet.go:151]: https://github.com/monetarium/monetarium-dex/blob/59769704d308499eec5ea4840916a5067f923256/client/core/wallet.go#L151
[dex:client/core/wallet.go:151-186]: https://github.com/monetarium/monetarium-dex/blob/59769704d308499eec5ea4840916a5067f923256/client/core/wallet.go#L151-L186
[dex:client/core/wallet.go:126-137]: https://github.com/monetarium/monetarium-dex/blob/59769704d308499eec5ea4840916a5067f923256/client/core/wallet.go#L126-L137
[dex:client/core/core.go:479-489]: https://github.com/monetarium/monetarium-dex/blob/59769704d308499eec5ea4840916a5067f923256/client/core/core.go#L479-L489
[dex:client/core/core.go:3414]: https://github.com/monetarium/monetarium-dex/blob/59769704d308499eec5ea4840916a5067f923256/client/core/core.go#L3414
[dex:client/core/core.go:5234-5252]: https://github.com/monetarium/monetarium-dex/blob/59769704d308499eec5ea4840916a5067f923256/client/core/core.go#L5234-L5252
[dex:client/core/bond.go:523-527]: https://github.com/monetarium/monetarium-dex/blob/59769704d308499eec5ea4840916a5067f923256/client/core/bond.go#L523-L527
[dex:client/core/core.go:6747-6751]: https://github.com/monetarium/monetarium-dex/blob/59769704d308499eec5ea4840916a5067f923256/client/core/core.go#L6747-L6751
[dex:client/core/core.go:4301-4306]: https://github.com/monetarium/monetarium-dex/blob/59769704d308499eec5ea4840916a5067f923256/client/core/core.go#L4301-L4306
[dex:client/core/core.go:7173]: https://github.com/monetarium/monetarium-dex/blob/59769704d308499eec5ea4840916a5067f923256/client/core/core.go#L7173
[dex:client/asset/mon/mon.go:1245-1261]: https://github.com/monetarium/monetarium-dex/blob/59769704d308499eec5ea4840916a5067f923256/client/asset/mon/mon.go#L1245-L1261
[dex:client/core/bond.go:695]: https://github.com/monetarium/monetarium-dex/blob/59769704d308499eec5ea4840916a5067f923256/client/core/bond.go#L695
[dex:client/core/core.go:5559]: https://github.com/monetarium/monetarium-dex/blob/59769704d308499eec5ea4840916a5067f923256/client/core/core.go#L5559
[dex:server/swap/swap.go:1128-1131]: https://github.com/monetarium/monetarium-dex/blob/59769704d308499eec5ea4840916a5067f923256/server/swap/swap.go#L1128-L1131
[dex:client/core/bond.go:193-197]: https://github.com/monetarium/monetarium-dex/blob/59769704d308499eec5ea4840916a5067f923256/client/core/bond.go#L193-L197
[dex:client/core/bond.go:226-229]: https://github.com/monetarium/monetarium-dex/blob/59769704d308499eec5ea4840916a5067f923256/client/core/bond.go#L226-L229
[dex:server/swap/swap.go:1156-1161]: https://github.com/monetarium/monetarium-dex/blob/59769704d308499eec5ea4840916a5067f923256/server/swap/swap.go#L1156-L1161
[dex:server/swap/swap.go:1230-1236]: https://github.com/monetarium/monetarium-dex/blob/59769704d308499eec5ea4840916a5067f923256/server/swap/swap.go#L1230-L1236
[skarb:ui/page/seedbackup/save_seed.go:126-127]: https://github.com/monetarium/skarb-wallet/blob/97cac0abbb2bfbcc118f0683dbe68685b18c6443/ui/page/seedbackup/save_seed.go#L126-L127
[skarb:libwallet/assets/wallet/wallet_shared.go:21-64]: https://github.com/monetarium/skarb-wallet/blob/97cac0abbb2bfbcc118f0683dbe68685b18c6443/libwallet/assets/wallet/wallet_shared.go#L21-L64
[skarb:libwallet/dcr.go:128-166]: https://github.com/monetarium/skarb-wallet/blob/97cac0abbb2bfbcc118f0683dbe68685b18c6443/libwallet/dcr.go#L128-L166
[skarb:libwallet/assets_manager.go:104-137]: https://github.com/monetarium/skarb-wallet/blob/97cac0abbb2bfbcc118f0683dbe68685b18c6443/libwallet/assets_manager.go#L104-L137
[dex:client/core/certs.go:45-55]: https://github.com/monetarium/monetarium-dex/blob/59769704d308499eec5ea4840916a5067f923256/client/core/certs.go#L45-L55
[dex:dex/asset.go:22-23]: https://github.com/monetarium/monetarium-dex/blob/59769704d308499eec5ea4840916a5067f923256/dex/asset.go#L22-L23
[dex:dex/asset.go:83-92]: https://github.com/monetarium/monetarium-dex/blob/59769704d308499eec5ea4840916a5067f923256/dex/asset.go#L83-L92
[dex:client/core/core.go:1732-1748]: https://github.com/monetarium/monetarium-dex/blob/59769704d308499eec5ea4840916a5067f923256/client/core/core.go#L1732-L1748
[skarb:ui/page/settings/app_settings_page.go:893-915]: https://github.com/monetarium/skarb-wallet/blob/97cac0abbb2bfbcc118f0683dbe68685b18c6443/ui/page/settings/app_settings_page.go#L893-L915
[skarb:ui/load/appinfo.go:209]: https://github.com/monetarium/skarb-wallet/blob/97cac0abbb2bfbcc118f0683dbe68685b18c6443/ui/load/appinfo.go#L209
[skarb:ui/load/appinfo.go:150-158]: https://github.com/monetarium/skarb-wallet/blob/97cac0abbb2bfbcc118f0683dbe68685b18c6443/ui/load/appinfo.go#L150-L158
[dex:client/asset/mon/hostwallet.go:31-39]: https://github.com/monetarium/monetarium-dex/blob/c5ba192eea790672e1a3037daa03159f4fac5b4e/client/asset/mon/hostwallet.go#L31-L39
[dex:dex/asset.go:27-60]: https://github.com/monetarium/monetarium-dex/blob/59769704d308499eec5ea4840916a5067f923256/dex/asset.go#L27-L60
[dex:dex/asset.go:62-80]: https://github.com/monetarium/monetarium-dex/blob/59769704d308499eec5ea4840916a5067f923256/dex/asset.go#L62-L80
[dex:go.mod:21]: https://github.com/monetarium/monetarium-dex/blob/59769704d308499eec5ea4840916a5067f923256/go.mod#L21
[dex:go.mod:58]: https://github.com/monetarium/monetarium-dex/blob/59769704d308499eec5ea4840916a5067f923256/go.mod#L58
