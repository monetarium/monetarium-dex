# Skarb stage: invariants for trading inside Skarb

VAR/BTC and VAR/LTC trading inside the Skarb wallet, after the proof of concept (PoC). The PoC's
invariants, [`../var-port/invariants.md`](../var-port/invariants.md) items 1-10, still hold.
They were tested on the DEX driver's own RPC and SPV wallets, on the `monetarium-wallet`
library this repository pins. Skarb built against its own vendored copy of that library (SKARB
[`go.mod:132`][skarb:go.mod:132]), the library that signs the DEX's VAR transactions (DEX
[`client/asset/mon/spv.go:753`][dex:client/asset/mon/spv.go:753]), until steps 1-2 of
[`plan.md`](plan.md) replaced that copy with wallet `v1.3.15`, the release this repository pins,
so items 1 and 2 carry over to Skarb. This file adds what Skarb changes: the VAR wallet is Skarb's
own, joined to the DEX through a seam; the users are real users on mainnet; and the app runs only
while the user keeps it open.

As in the PoC file, an invariant here is a failure that is silent or shows up late. How each
test runs is the job of the Skarb-stage plan, [`plan.md`](plan.md).

## The shape these invariants assume

Decided on 2026-11-23; the client accepted the BTC and LTC wallets, the trading account and the
accepted risks below on 2026-11-26. SKA trading is a separate, later stage.

- **Platforms:** desktop only (macOS, Windows, Linux). Skarb ships no mobile build yet (SKARB
  [`README.md:7-12`][skarb:README.md:7-12]); mobile trading is a later stage, after a Skarb
  mobile release.
- **BTC and LTC:** DCRDEX's built-in native SPV wallets. Their keys come from the DEX app seed
  (DEX [`client/core/core.go:2904-2925`][dex:client/core/core.go:2904-2925]).
- **One backup:** Skarb derives the DEX app seed from the seed of the VAR trading wallet,
  domain-separated, and passes it to `InitializeClient` as the restoration seed (DEX
  [`client/core/core.go:4442`][dex:client/core/core.go:4442]). Skarb never shows or exports the DEX
  app seed.
- **VAR trading wallet:** one Skarb wallet, fixed for the life of the DEX data, trading from a
  dedicated account that Skarb creates and the user funds by an ordinary transaction from within
  that wallet, so its staking is untouched. While trading is on, the trading account buys no
  tickets: Skarb's ticket purchase excludes it. Changing the trading wallet is a reset of the DEX
  data.
- **VAR seam:** `client/asset/mon` wraps Skarb's in-process `monetarium-wallet` wallet, so the
  Monetarium rules of the driver's SPV wallet apply unchanged. Skarb does not re-implement them.
- **DEX login:** Skarb logs in to the DEX when it starts, with its startup passphrase as the DEX app
  password. Trading requires a startup passphrase, which Skarb otherwise leaves optional and core
  requires (DEX [`client/core/core.go:4525-4526`][dex:client/core/core.go:4525-4526]), not a PIN,
  and a change to it changes the DEX password ([`:3493`][dex:client/core/core.go:3493]). So trades
  resume with the app once login succeeds; after a failed login the user may continue without
  trading, and swaps and bond refunds then wait until trading starts (plan.md step 5).
- **Lock times:** on mainnet, DCRDEX's defaults, 8 hours for the taker and 20 hours for the maker
  (DEX [`dex/asset.go:17-18`][dex:dex/asset.go:17-18]). They are global and fixed on mainnet, so VAR
  cannot have its own. On testnet they are 4 and 10 hours (plan.md step 5).
- **Accepted risks:** a lost DEX database is not recoverable from the seed for swaps in flight or
  for a bond in its last ~30 days, whose coins are lost, and there is no database export (item 14),
  and a bond stays locked while the server is gone with an order booked (item 14), and a bond
  broadcast but not yet stored by the server is lost on a restore from the seed (item 14); a swap
  fails, and a taker's coins can be lost, when Skarb cannot run a redeem before its deadline because
  the lid is closed, the computer is shut down, restarted (an operating-system update included) or
  loses power, Skarb is forced to quit or crashes, or the network is lost (item 15). A maker
  redeeming a BTC or LTC contract just before the taker's lock time can lose its coins by the same
  causes; core narrows that case with a margin, and what remains is accepted: a redeem sent before
  the margin and still unconfirmed when the taker can refund. Idle sleep after the computer refuses
  Skarb's sleep inhibitor is accepted too (item 15). Two installs restored from one seed and run at
  once share one DEX account and the same coins (item 13); Skarb's user-facing text says to trade
  from one install at a time. Also accepted on 2026-12-02, separately from the client's acceptance
  on 2026-11-26: with trading on, the startup passphrase also guards the spending passphrase. The
  trading account's passphrase equals the spending passphrase and core stores it encrypted with the
  app password, the startup passphrase, in its database (DEX
  [`client/core/core.go:3912`][dex:client/core/core.go:3912]); so the VAR wallet is guarded by the
  weaker of the two, and the startup passphrase can be guessed offline against that file. A random
  account passphrase held only in core was rejected, because a lost DEX database (an ordinary
  failure, not an attack) would lock the trading account's VAR until a seed restore.

Versions read, each citation linking to the file at that commit:

- DEX = this repository, `main` at `49a91dc7`; the maker's redeem margin in
  `client/core/trade.go` at `fdc27ee7`
- SKARB = `skarb-wallet` `3e8790cf` (main), which pins DCRDEX `v1.0.6` and replaces
  `monetarium-wallet` with a vendored copy, `v1.3.10` plus local changes
- WAL = `monetarium-wallet` `42aa5102` (main) and tags `v1.3.14` and `v1.3.15`
- NODE = `monetarium-node` `e1b5d170` (main)

## Funds at risk

### 11. Skarb's wallet follows node rules for maturity and dust

Moved here from the PoC file; the number is kept.

- **Side:** client, Skarb's embedded wallet.
- **Why it can break:** Skarb's vendored wallet differed from the node in two places that wallet
  main has fixed. `v1.3.14` still has both bugs; `v1.3.15` has both fixes.
  - **Maturity:** it applied coinbase maturity only to coinbase outputs, not to outputs of
    transactions with an expiry (SKARB
    [`_vendored/monetarium-wallet/wallet/wallet.go:4619-4624`][skarb:_vendored/monetarium-wallet/wallet/wallet.go:4619-4624]);
    the node requires it for both (NODE
    [`validate.go:4247-4258`][node:internal/blockchain/validate.go:4247-4258]; WAL
    [`wallet/wallet.go:4599-4607`][wallet:wallet/wallet.go:4599-4607]). The server accepts
    such a coin; the swap is then rejected (`ErrExpiryTxSpentEarly`).
  - **Dust:** its dust rule left out the coin-type byte (SKARB
    [`_vendored/monetarium-wallet/wallet/txrules/rules.go:52-64`][skarb:_vendored/monetarium-wallet/wallet/txrules/rules.go:52-64]),
    so transactions it built itself (tickets, VSP fees) could carry change the node calls dust.
- **Exposed by:** a Skarb wallet that receives a transaction with an expiry and places and
  fills an order within coinbase maturity; a Skarb-built transaction whose change sits just
  above the vendored dust threshold.

### 12. The trading wallet keeps the driver's Monetarium rules through Skarb's seam

- **Side:** client.
- **Why it can break:** the driver's own SPV wallet holds three Monetarium rules:
  - funding lists only VAR outputs (item 6; DEX
    [`client/asset/mon/spv.go:637-640`][dex:client/asset/mon/spv.go:637-640]);
  - funding leaves out staker-fee outputs, and the spendable balance subtracts them, from
    decimal strings (item 8; [`:630-633`][dex:client/asset/mon/spv.go:630-633],
    [`:587-611`][dex:client/asset/mon/spv.go:587-611]);
  - an output's confirmations are counted from the tip, as `TestSwapConfirmationsSPVCredit`
    checks ([`:710-717`][dex:client/asset/mon/spv.go:710-717]).

  The seam also lets a host supply a `Wallet` of its own through `RegisterCustomWallet` (DEX
  [`client/asset/mon/wallet.go:38`][dex:client/asset/mon/wallet.go:38]). The shape puts the
  wrapper in `client/asset/mon` instead: a `Wallet` written in Skarb that lists, balances or
  counts confirmations its own way would drop these rules where no driver test runs. An SKA
  output funding a VAR swap, or a staker-fee output the node later respends, fails only at
  broadcast or after it.
- **Exposed by:** a trading account holding an SKA1 output, a staker-fee output and a VAR
  output, read through the seam Skarb uses: funding takes only the VAR output, and `Available`
  leaves out the staker-fee output; and the driver's SPV-wallet tests for these three rules run
  against that seam, with its harness tests over an in-process wallet.

## Failed swap or rejected order

### 13. A coin funding an order is spent only by that order's swap

- **Side:** client.
- **Why it can break:** the DEX keeps an order's funding coins out of other spends by locking
  them in the wallet (DEX
  [`client/asset/mon/mon.go:2875-2888`][dex:client/asset/mon/mon.go:2875-2888]). Skarb's coin
  list skips locked coins (SKARB
  [`libwallet/assets/dcr/accounts.go:218-221`][skarb:libwallet/assets/dcr/accounts.go:218-221]),
  and that list, or the coins the user picked from it, is the only filter on a Skarb send
  except a Max send with no picked coins: Skarb passes the wallet its own input source (SKARB
  [`libwallet/assets/dcr/txauthor.go:852-856`][skarb:libwallet/assets/dcr/txauthor.go:852-856],
  [`:943`][skarb:libwallet/assets/dcr/txauthor.go:943]), and the wallet skips locked coins only
  when it gets none
  ([`_vendored/monetarium-wallet/wallet/createtx.go:206-211`][skarb:_vendored/monetarium-wallet/wallet/createtx.go:206-211]).
  Two gaps, both closed by plan.md step 5:
  - **Before login:** the wallet keeps locks in memory only (WAL
    [`wallet/wallet.go:183`][wallet:wallet/wallet.go:183]). After a restart they are set again only
    when DEX core logs in and resumes its trades (DEX
    [`client/core/core.go:7752`][dex:client/core/core.go:7752]). A send from the trading account
    between Skarb's start and DEX login could spend them; now no wallet page opens before login, and
    such a send is refused while core is not running.
  - **Between listing a send's coins and its publish:** Skarb lists the coins, the user may pick
    from them, Skarb built the send without locking its inputs (SKARB
    [`libwallet/assets/dcr/txauthor.go:560`][skarb:libwallet/assets/dcr/txauthor.go:560]) and
    published it later ([`:651`][skarb:libwallet/assets/dcr/txauthor.go:651]). Until then those
    coins still listed as unspent, so a DEX funding call in between could select the same coin; now
    Skarb locks them from the build to the publish.

  A matched order whose coins are gone fails when its swap is due: the match is revoked and the
  account's score drops. No coins are lost, but a counterparty that already swapped waits for its
  lock time to refund. A booked order whose coins are gone at login is canceled when core connects
  to the server (DEX [`client/core/core.go:7115-7136`][dex:client/core/core.go:7115-7136]). A wallet
  unlock, other than a send's, also retries unpaid VSP fees in the background (SKARB
  [`libwallet/assets/dcr/ticket.go:410-425`][skarb:libwallet/assets/dcr/ticket.go:410-425]), which
  would spend from a ticket's account before DEX login; while trading is on the trading account buys
  none, so it can hold only one bought while trading was off.
- **Accepted risk:** two installs restored from one seed and run at once: the locks of one do
  not exist in the other, so each can spend what the other locked. Skarb's user-facing text
  says to trade from one install at a time.
- **Exposed by:** an order booked, Skarb restarted, and a send from the trading account before
  DEX login; a DEX `FundOrder` between Skarb listing a send's coins and its publish, from the
  same account; a ticket purchase from the trading account, which Skarb refuses while trading is on.

### 14. Funds the DEX holds are recoverable from the trading wallet's seed, or Skarb keeps them

- **Side:** client.
- **Why it can break:** the native BTC and LTC wallets (DEX
  [`client/core/core.go:2904-2925`][dex:client/core/core.go:2904-2925]) and every bond (DEX
  [`client/core/bond.go:1102-1104`][dex:client/core/bond.go:1102-1104]) take their keys from the
  DEX app seed.
  - **The derivation:** if a later Skarb version derives the DEX app seed differently, a
    restore yields another seed, and the BTC and LTC funds and the bonds do not show up. Nothing
    reports it.
  - **Bonds:** after a restore, core rebuilds the bonds the server reports and finds their keys from
    the app seed. The server reports a bond only while its lock time is more than the server's bond
    expiry (30 days on mainnet) away (DEX
    [`server/auth/auth.go:1513`][dex:server/auth/auth.go:1513],
    [`dex/asset.go:22`][dex:dex/asset.go:22],
    [`client/core/core.go:6705-6733`][dex:client/core/core.go:6705-6733]). So after a seed restore,
    a bond in its last ~30 days is not found, and its coins are lost. With bond renewal on there is
    usually one such bond. Two conditions held this up, both closed (a third, a suspended account,
    is accepted below): on a fresh profile core dropped a reported bond, since `findBond` saved it
    before the restored account was in the DB (DEX
    [`client/core/core.go:6747-6751`][dex:client/core/core.go:6747-6751],
    [`:4301-4306`][dex:client/core/core.go:4301-4306]), which plan.md step 7's fix changed; and core
    refunds a bond only while its wallet is unlocked, which `Login` does only for the current bond
    asset's wallet on an enabled account with a target tier set
    ([`client/core/core.go:5234-5252`][dex:client/core/core.go:5234-5252],
    [`client/core/bond.go:523-527`][dex:client/core/bond.go:523-527]), so Skarb unlocks its trading
    wallets after `Login`. A bond broadcast but not yet stored by the server, until it has the
    server's bond confirmations and the client's postbond has reached the server (longer while the
    server cannot be reached, and again with each renewal), is reported by nobody, and a restore
    from the seed loses it.
  - **Swaps in flight** need the DEX database: a fresh instance "lacks any order or match
    history" (DEX [`client/core/core.go:4253-4255`][dex:client/core/core.go:4253-4255]).

  So deleting the trading wallet, resetting the DEX data or switching the trading wallet in-app
  can strand funds that a seed restore does not bring back.
- **Accepted risk:** losing the DEX database outside the app (a lost device, a wiped app directory)
  while a swap is in flight or a bond is in its last ~30 days. There is no database export. Skarb
  states this limit in its user-facing text, and a deletion, reset or switch with none of plan.md
  step 5's blockers goes ahead only after a confirm that says it deletes this computer's trading
  data, with a line for each BTC or LTC remainder too small to send. Also accepted: if the server
  goes away while an order is booked, the account cannot be disabled and the order cannot be
  canceled, so the bond stays locked until the server returns. Also accepted: a bond broadcast but
  not yet stored by the server is lost on a restore from the seed. Also accepted: discovery after a
  restore waits for the BTC and LTC syncs, so a stalled sync can hold it until the server no longer
  reports a bond, which is then lost (plan.md step 7). Also accepted: discovery after a seed restore
  skips the key of an account the server has suspended. With no record of the server in core's DB
  yet, core drops that account's bonds and does not refund them. Skarb stores a view-only record
  before discovery, and with it core refunds such a bond after its lock time, once core has
  restarted. Until that bond expires on the server (its lock time minus the server's bond expiry),
  core offers it to the server at login and reconnect, which the server refuses, and counts it as a
  tier of the account in use: with `penaltyComps` 0 that account's renewal comes late if its own
  bond is the older one, and with `penaltyComps` 1 core can post one bond it does not need
  (`TestSkippedBondRestore`).
- **Exposed by:**
  - a fixed test vector: a given trading-wallet seed gives a given DEX app seed in every
    version;
  - a restore from the trading wallet's seed into a fresh profile, holding a bond the server
    still reports and BTC and LTC balances: the bond is found at discovery and, after a restart
    before its lock time, refunded, and the balances show;
  - deletion, reset and switch attempts while a match is active, while a bond is unrefunded (one
    broadcast and not yet stored by the server included), and while a BTC or LTC balance can be sent
    out by plan.md step 5's rule: each is refused.

### 15. Skarb stays up for each redeem before the counterparty's lock time

- **Side:** client.
- **Why it can break:** each side must redeem before the other side's lock time, counted from
  the match: on mainnet 8 hours for the taker's contract, 20 hours for the maker's (DEX
  [`client/core/trade.go:2333-2339`][dex:client/core/trade.go:2333-2339]).
  - **The taker** redeems second. If Skarb does not run between the maker's redeem and the
    maker's lock time, the maker can redeem the taker's contract and then refund its own.
  - **The maker** redeems first. Core does not send its first redeem once less than 1/8 of the
    taker's 8 hours is left to its lock time, 1 hour on mainnet (plan.md step 4, DEX
    [`client/core/trade.go:1749-1778`][dex:client/core/trade.go:1749-1778]); both sides then refund,
    each after its own lock time ([`:1702-1740`][dex:client/core/trade.go:1702-1740]). A redeem
    broadcast before that has revealed the secret. If it is still unconfirmed when the chain's
    median time passes the lock time, and the chain's nodes let a later spend replace it, the taker
    can refund its own contract in its place and redeem the maker's with the secret. The Monetarium
    node refuses a second spend of a contract (NODE
    [`internal/mempool/mempool.go:1055-1058`][node:internal/mempool/mempool.go:1055-1058]), so this
    concerns a maker redeeming a BTC or LTC contract.

  Skarb has no background process, and core resumes its trades only at DEX login (DEX
  [`client/core/core.go:4669`][dex:client/core/core.go:4669]). So a swap step runs only while Skarb
  is open, logged in to the DEX and online, on a computer that is awake. DEX core refuses to log out
  while an order is active (DEX
  [`client/core/core.go:4918-4921`][dex:client/core/core.go:4918-4921]), and a shutdown that stops
  core without that check bypasses the refusal. On mobile the operating system stops background
  apps. Core unlocks the trading wallet with the copy of the password the DEX stores for it that it
  decrypted at its last unlock, and does not check it while the wallet is unlocked (DEX
  [`client/core/wallet.go:167-169`][dex:client/core/wallet.go:167-169]): a spending passphrase
  changed in Skarb shows only when core next unlocks the locked wallet: to place an order, at each
  login by Skarb's unlock after it, or to run a swap, redeem or refund, which uses the cached copy
  until Skarb has core reopen the wallet (plan.md step 5).
- **What Skarb does:** while any match of this account is active (neither complete nor refunded; a
  taker's refund, and any refund sent while our swap was not known to be mined, counts once it is
  confirmed or core stops watching it), Skarb warns on quit, naming the swap and its deadline and
  asking to confirm, gives the same warning when the user turns off the trading wallet's sync, which
  stops its network backend (SKARB
  [`ui/page/root/home_page.go:259-265`][skarb:ui/page/root/home_page.go:259-265],
  [`libwallet/assets/dcr/sync.go:346`][skarb:libwallet/assets/dcr/sync.go:346]), and holds an
  idle-sleep inhibitor on macOS, Windows and Linux. Its user-facing text says to keep the computer
  on with Skarb running until swaps complete. No build without the quit warning and the idle-sleep
  inhibitor offers trading, which leaves mobile out. When the user changes the trading wallet's
  spending passphrase, Skarb updates the password the DEX stores for it (DEX
  [`client/core/core.go:3912`][dex:client/core/core.go:3912]) and, with the account locked, has core
  reopen the VAR wallet so that its cached copy is the new one (plan.md step 5).
- **Accepted risk:** a closed lid, a shutdown or restart (an operating-system update included), a
  power loss, a forced quit, a crash or a network loss that keeps Skarb from running a redeem before
  its deadline; idle sleep after the computer refuses Skarb's sleep inhibitor; and the maker's late
  BTC or LTC redeem above only when it was sent before the margin and is still unconfirmed when the
  taker can refund.
- **Exposed by:** quitting Skarb, or turning off the trading wallet's sync, with an active match:
  the user is told which swap and until when, and the action waits for confirmation; the computer's
  idle sleep held off while any match is active and released after the last one ends; removing the
  startup passphrase while core is initialized is refused, and changing it keeps the DEX login at
  start working; an order, a login and a swap, redeem and refund after the trading wallet's spending
  passphrase changed and Skarb locked the wallet, and the swap of a match made before the change; a
  mobile build of Skarb offers no trading.

## Not invariants

- **Skarb locks the wallet** on its own actions (signing a message, creating an account, restarting
  sync). Before each swap, redeem and refund, core unlocks it again with its cached copy of the
  password the DEX stores for the wallet; item 15 keeps both current (DEX
  [`client/core/trade.go:2059`][dex:client/core/trade.go:2059],
  [`:2084`][dex:client/core/trade.go:2084], [`:2111`][dex:client/core/trade.go:2111],
  [`:3028`][dex:client/core/trade.go:3028]).
- **VAR lock times under SKA load:** in the PoC's load runs on node `v1.3.14`, with SKA filling its
  share and VAR traffic filling VAR's 10%, every DEX VAR transaction, paying at or above the load's
  rate, was mined 1 block after its broadcast ([`../var-port/plan.md`](../var-port/plan.md), step
  9). Blocks are 5 minutes apart on mainnet, against lock times of hours.
- **Private redeem and refund** come with DCRDEX `release-v1.1`; no invariant here needs them.

[dex:client/asset/mon/mon.go:2875-2888]: https://github.com/monetarium/monetarium-dex/blob/49a91dc7b1d64a28bd35f6da020a5dd70fded300/client/asset/mon/mon.go#L2875-L2888
[dex:client/asset/mon/spv.go:587-611]: https://github.com/monetarium/monetarium-dex/blob/49a91dc7b1d64a28bd35f6da020a5dd70fded300/client/asset/mon/spv.go#L587-L611
[dex:client/asset/mon/spv.go:630-633]: https://github.com/monetarium/monetarium-dex/blob/49a91dc7b1d64a28bd35f6da020a5dd70fded300/client/asset/mon/spv.go#L630-L633
[dex:client/asset/mon/spv.go:637-640]: https://github.com/monetarium/monetarium-dex/blob/49a91dc7b1d64a28bd35f6da020a5dd70fded300/client/asset/mon/spv.go#L637-L640
[dex:client/asset/mon/spv.go:710-717]: https://github.com/monetarium/monetarium-dex/blob/49a91dc7b1d64a28bd35f6da020a5dd70fded300/client/asset/mon/spv.go#L710-L717
[dex:client/asset/mon/spv.go:753]: https://github.com/monetarium/monetarium-dex/blob/49a91dc7b1d64a28bd35f6da020a5dd70fded300/client/asset/mon/spv.go#L753
[dex:client/asset/mon/wallet.go:38]: https://github.com/monetarium/monetarium-dex/blob/49a91dc7b1d64a28bd35f6da020a5dd70fded300/client/asset/mon/wallet.go#L38
[dex:client/core/bond.go:1102-1104]: https://github.com/monetarium/monetarium-dex/blob/49a91dc7b1d64a28bd35f6da020a5dd70fded300/client/core/bond.go#L1102-L1104
[dex:client/core/core.go:2904-2925]: https://github.com/monetarium/monetarium-dex/blob/49a91dc7b1d64a28bd35f6da020a5dd70fded300/client/core/core.go#L2904-L2925
[dex:client/core/core.go:4253-4255]: https://github.com/monetarium/monetarium-dex/blob/49a91dc7b1d64a28bd35f6da020a5dd70fded300/client/core/core.go#L4253-L4255
[dex:client/core/core.go:3493]: https://github.com/monetarium/monetarium-dex/blob/49a91dc7b1d64a28bd35f6da020a5dd70fded300/client/core/core.go#L3493
[dex:client/core/core.go:3912]: https://github.com/monetarium/monetarium-dex/blob/49a91dc7b1d64a28bd35f6da020a5dd70fded300/client/core/core.go#L3912
[dex:client/core/core.go:4442]: https://github.com/monetarium/monetarium-dex/blob/49a91dc7b1d64a28bd35f6da020a5dd70fded300/client/core/core.go#L4442
[dex:client/core/core.go:4525-4526]: https://github.com/monetarium/monetarium-dex/blob/49a91dc7b1d64a28bd35f6da020a5dd70fded300/client/core/core.go#L4525-L4526
[dex:client/core/core.go:4918-4921]: https://github.com/monetarium/monetarium-dex/blob/49a91dc7b1d64a28bd35f6da020a5dd70fded300/client/core/core.go#L4918-L4921
[dex:client/core/core.go:6705-6733]: https://github.com/monetarium/monetarium-dex/blob/49a91dc7b1d64a28bd35f6da020a5dd70fded300/client/core/core.go#L6705-L6733
[dex:client/core/core.go:7115-7136]: https://github.com/monetarium/monetarium-dex/blob/49a91dc7b1d64a28bd35f6da020a5dd70fded300/client/core/core.go#L7115-L7136
[dex:client/core/core.go:4669]: https://github.com/monetarium/monetarium-dex/blob/49a91dc7b1d64a28bd35f6da020a5dd70fded300/client/core/core.go#L4669
[dex:client/core/core.go:7752]: https://github.com/monetarium/monetarium-dex/blob/49a91dc7b1d64a28bd35f6da020a5dd70fded300/client/core/core.go#L7752
[dex:client/core/trade.go:2333-2339]: https://github.com/monetarium/monetarium-dex/blob/49a91dc7b1d64a28bd35f6da020a5dd70fded300/client/core/trade.go#L2333-L2339
[dex:client/core/wallet.go:167-169]: https://github.com/monetarium/monetarium-dex/blob/49a91dc7b1d64a28bd35f6da020a5dd70fded300/client/core/wallet.go#L167-L169
[dex:client/core/trade.go:1749-1778]: https://github.com/monetarium/monetarium-dex/blob/fdc27ee7f996cd5f657009cc487e0c68a2f6a462/client/core/trade.go#L1749-L1778
[dex:client/core/trade.go:1702-1740]: https://github.com/monetarium/monetarium-dex/blob/49a91dc7b1d64a28bd35f6da020a5dd70fded300/client/core/trade.go#L1702-L1740
[dex:client/core/trade.go:2059]: https://github.com/monetarium/monetarium-dex/blob/49a91dc7b1d64a28bd35f6da020a5dd70fded300/client/core/trade.go#L2059
[dex:client/core/trade.go:2084]: https://github.com/monetarium/monetarium-dex/blob/49a91dc7b1d64a28bd35f6da020a5dd70fded300/client/core/trade.go#L2084
[dex:client/core/trade.go:2111]: https://github.com/monetarium/monetarium-dex/blob/49a91dc7b1d64a28bd35f6da020a5dd70fded300/client/core/trade.go#L2111
[dex:client/core/trade.go:3028]: https://github.com/monetarium/monetarium-dex/blob/49a91dc7b1d64a28bd35f6da020a5dd70fded300/client/core/trade.go#L3028
[dex:dex/asset.go:17-18]: https://github.com/monetarium/monetarium-dex/blob/49a91dc7b1d64a28bd35f6da020a5dd70fded300/dex/asset.go#L17-L18
[dex:server/auth/auth.go:1513]: https://github.com/monetarium/monetarium-dex/blob/49a91dc7b1d64a28bd35f6da020a5dd70fded300/server/auth/auth.go#L1513
[dex:dex/asset.go:22]: https://github.com/monetarium/monetarium-dex/blob/49a91dc7b1d64a28bd35f6da020a5dd70fded300/dex/asset.go#L22
[dex:client/core/core.go:6747-6751]: https://github.com/monetarium/monetarium-dex/blob/49a91dc7b1d64a28bd35f6da020a5dd70fded300/client/core/core.go#L6747-L6751
[dex:client/core/core.go:4301-4306]: https://github.com/monetarium/monetarium-dex/blob/49a91dc7b1d64a28bd35f6da020a5dd70fded300/client/core/core.go#L4301-L4306
[dex:client/core/core.go:5234-5252]: https://github.com/monetarium/monetarium-dex/blob/49a91dc7b1d64a28bd35f6da020a5dd70fded300/client/core/core.go#L5234-L5252
[dex:client/core/bond.go:523-527]: https://github.com/monetarium/monetarium-dex/blob/49a91dc7b1d64a28bd35f6da020a5dd70fded300/client/core/bond.go#L523-L527
[node:internal/mempool/mempool.go:1055-1058]: https://github.com/monetarium/monetarium-node/blob/e1b5d1700798ce63f252f39354432a146f8e429c/internal/mempool/mempool.go#L1055-L1058
[node:internal/blockchain/validate.go:4247-4258]: https://github.com/monetarium/monetarium-node/blob/e1b5d1700798ce63f252f39354432a146f8e429c/internal/blockchain/validate.go#L4247-L4258
[skarb:go.mod:132]: https://github.com/monetarium/skarb-wallet/blob/3e8790cfdeb84aae38805d2713b73ac6559303d0/go.mod#L132
[skarb:README.md:7-12]: https://github.com/monetarium/skarb-wallet/blob/3e8790cfdeb84aae38805d2713b73ac6559303d0/README.md#L7-L12
[skarb:_vendored/monetarium-wallet/wallet/txrules/rules.go:52-64]: https://github.com/monetarium/skarb-wallet/blob/3e8790cfdeb84aae38805d2713b73ac6559303d0/_vendored/monetarium-wallet/wallet/txrules/rules.go#L52-L64
[skarb:_vendored/monetarium-wallet/wallet/wallet.go:4619-4624]: https://github.com/monetarium/skarb-wallet/blob/3e8790cfdeb84aae38805d2713b73ac6559303d0/_vendored/monetarium-wallet/wallet/wallet.go#L4619-L4624
[skarb:libwallet/assets/dcr/txauthor.go:560]: https://github.com/monetarium/skarb-wallet/blob/3e8790cfdeb84aae38805d2713b73ac6559303d0/libwallet/assets/dcr/txauthor.go#L560
[skarb:libwallet/assets/dcr/txauthor.go:651]: https://github.com/monetarium/skarb-wallet/blob/3e8790cfdeb84aae38805d2713b73ac6559303d0/libwallet/assets/dcr/txauthor.go#L651
[skarb:_vendored/monetarium-wallet/wallet/createtx.go:206-211]: https://github.com/monetarium/skarb-wallet/blob/3e8790cfdeb84aae38805d2713b73ac6559303d0/_vendored/monetarium-wallet/wallet/createtx.go#L206-L211
[skarb:libwallet/assets/dcr/txauthor.go:852-856]: https://github.com/monetarium/skarb-wallet/blob/3e8790cfdeb84aae38805d2713b73ac6559303d0/libwallet/assets/dcr/txauthor.go#L852-L856
[skarb:libwallet/assets/dcr/txauthor.go:943]: https://github.com/monetarium/skarb-wallet/blob/3e8790cfdeb84aae38805d2713b73ac6559303d0/libwallet/assets/dcr/txauthor.go#L943
[skarb:libwallet/assets/dcr/ticket.go:410-425]: https://github.com/monetarium/skarb-wallet/blob/3e8790cfdeb84aae38805d2713b73ac6559303d0/libwallet/assets/dcr/ticket.go#L410-L425
[skarb:libwallet/assets/dcr/sync.go:346]: https://github.com/monetarium/skarb-wallet/blob/3e8790cfdeb84aae38805d2713b73ac6559303d0/libwallet/assets/dcr/sync.go#L346
[skarb:ui/page/root/home_page.go:259-265]: https://github.com/monetarium/skarb-wallet/blob/3e8790cfdeb84aae38805d2713b73ac6559303d0/ui/page/root/home_page.go#L259-L265
[skarb:libwallet/assets/dcr/accounts.go:218-221]: https://github.com/monetarium/skarb-wallet/blob/3e8790cfdeb84aae38805d2713b73ac6559303d0/libwallet/assets/dcr/accounts.go#L218-L221
[wallet:wallet/wallet.go:183]: https://github.com/monetarium/monetarium-wallet/blob/42aa5102b0a29e9e741cad6532d8fce749f120fa/wallet/wallet.go#L183
[wallet:wallet/wallet.go:4599-4607]: https://github.com/monetarium/monetarium-wallet/blob/42aa5102b0a29e9e741cad6532d8fce749f120fa/wallet/wallet.go#L4599-L4607
