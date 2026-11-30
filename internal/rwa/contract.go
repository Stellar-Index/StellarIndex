package rwa

import (
	"sort"
	"strings"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
)

// The contract arm: how a Soroban-issued token qualifies with no (code, issuer) pair to bind a
// declaration to (docs/methodology/rwa-definition.md, "The contract arm").
//
// R2 is impossible for a contract and was never the guard (R3 kept impersonators out), so C2
// requires an independent party to name this exact address, either:
//
//  1. the curated directory, with an issuing-class tag: a review-gated identity system with a
//     scam vocabulary, so it attests and admits alone; or
//  2. an independent listing directory AND an in-repo curated binding: a listing exists for price
//     aggregation and only corroborates, and this repo vouching for itself is never independence.
//
// C4 then decides whether the token is a real-world instrument, never on the contract's own word.
// Deployer provenance, SEP-41 metadata as admission, and issuer SEP-1 naming the contract are
// rejected (no deployer edge; free to forge; not parsed).

// Contract-arm bases name WHY a contract token is an instrument (C4), served beside the
// classic bases so a consumer can filter on evidence strength.
const (
	// BasisCuratedContract: an ADR-0040 in-repo curated entry binds this exact address to a
	// named instrument and class.
	BasisCuratedContract = "curated_contract_instrument"
	// BasisContractOracleFeed: the contract-authored SEP-41 symbol is an ADR-0028 allow-listed
	// RWA code. Code-only identity on its own; admissible only because C2 already recognised
	// the address, as [BasisOracleFeed] is after R3.
	BasisContractOracleFeed = "contract_oracle_rwa_feed"
)

// Contract-arm recognition sources name WHICH party satisfied C2, served so a consumer can
// filter on recognition strength; the two are not interchangeable.
const (
	// RecognitionCuratedDirectory: the curated directory names this address with an
	// issuing-class tag. Admits alone.
	RecognitionCuratedDirectory = "curated_account_directory"
	// RecognitionListingCorroborated: a listing directory and an in-repo curated binding both
	// name this address. Neither admits alone.
	RecognitionListingCorroborated = "independent_listing_corroborating_curated_binding"
)

// ContractRecognitionSources lists the recognition vocabulary in a stable order.
func ContractRecognitionSources() []string {
	return []string{RecognitionCuratedDirectory, RecognitionListingCorroborated}
}

// Contract-arm refusals differ from the classic ones because the action differs (a curated
// entry, not an issuer file); C2's two arms get one reason per missing half so it says who can act.
const (
	RejectNotContract      = "not_a_contract_address"
	RejectContractNotNamed = "contract_not_named_in_directory"
	RejectContractNoTag    = "contract_named_without_issuing_tag"
	RejectContractScam     = "contract_scam_flagged"
	RejectNoContractBasis  = "no_real_world_instrument_basis_for_contract"
	// RejectContractIsClassicMemberSAC: the address is the SAC of an admitted classic member, the
	// same asset in its contract spelling; a second row would count its supply twice.
	RejectContractIsClassicMemberSAC = "contract_is_classic_member_sac"

	// RejectContractListedNotCurated: listed, no curated binding (arm 2's second half). The
	// commonest refusal by design: the listing holds stablecoins, wrapped BTC and the XLM SAC.
	RejectContractListedNotCurated = "contract_listed_without_curated_binding"
	// RejectContractCuratedNotListed: bound here, named by nobody else; publishing would be this
	// surface vouching for itself.
	RejectContractCuratedNotListed = "contract_curated_binding_without_independent_listing"
	// RejectContractListingUnavailable: the listing read failed or is past the recognition
	// bound, so arm 2 is closed. A read that did not answer may not report an absence.
	RejectContractListingUnavailable = "independent_listing_unavailable"
	// RejectContractCuratedTagsUnavailable: the tag read failed, so C3 cannot run and arm 2 is
	// closed. Kept apart from the listing outage: uncorrelated, and fixed by different syncs.
	RejectContractCuratedTagsUnavailable = "curated_tag_lookup_unavailable"
)

// contractRecognitionTags is narrower than [recognitionTags]: on a contract, `exchange` and
// `defi` mark AMM pools and routers (the directory tags Aquarius pools so) and `sdf` issues
// nothing. A contract without one is refused under [RejectContractNoTag] and counted.
var contractRecognitionTags = map[string]struct{}{
	"issuer":    {},
	"anchor":    {},
	"custodian": {},
}

// ContractRecognitionTags lists the contract recognition vocabulary in a stable order.
func ContractRecognitionTags() []string {
	out := make([]string, 0, len(contractRecognitionTags))
	for t := range contractRecognitionTags {
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}

// HasContractRecognitionTag matches tags case-insensitively after trimming, like every other reader of this column.
func HasContractRecognitionTag(tags []string) bool {
	for _, t := range tags {
		if _, ok := contractRecognitionTags[strings.ToLower(strings.TrimSpace(t))]; ok {
			return true
		}
	}
	return false
}

// ContractCandidate is one contract token with every input C1-C4 read; no valuation, so a market can never change membership.
type ContractCandidate struct {
	// ContractID is the C-strkey and the whole identity; two contracts calling themselves BENJI
	// are two assets.
	ContractID string
	// DirectoryNamed: the curated directory names this exact address, as the caller observed.
	DirectoryNamed bool
	// DirectoryTags is read on BOTH arms: the scam vocabulary lives only here, so the listing
	// arm must not skip the lookup.
	DirectoryTags []string
	// ListingNamed: a price-aggregation platform's coin-to-address map names this exact
	// address on Stellar. Half of arm 2; admits nothing alone.
	ListingNamed bool
	// ListingAvailable: the listing read answered within the recognition bound. When false
	// (no reader, failed read, stale cache) arm 2 is closed and ListingNamed is ignored.
	ListingAvailable bool
	// Symbol is the contract-authored METADATA symbol, used only by [BasisContractOracleFeed]
	// after recognition; empty when not captured.
	Symbol string
}

// QualifyContract applies C1-C4 in order; the reported reason is the requirement that would have had to change first.
func QualifyContract(c ContractCandidate) Verdict {
	// C1: a CRC-checked contract address; never join a supply query on an unverified id.
	if !canonical.IsContractID(strings.TrimSpace(c.ContractID)) {
		return Verdict{Reject: RejectNotContract}
	}
	// C3 runs before C2 so the scam flag binds both arms: the listing arm carries no flags.
	// The vocabulary is [ScamFlagged]'s one list, so nothing the serving gates withhold can
	// be admitted here.
	if ScamFlagged(c.DirectoryTags) {
		return Verdict{Reject: RejectContractScam}
	}
	// C2: independent naming of this exact address, the requirement an attacker must defeat.
	recognition, reject := contractRecognitionOf(c)
	if recognition == "" {
		return Verdict{Reject: reject}
	}
	// C4: the curated binding first, since it also names the class.
	if b, ok := contractInstrumentOf(c.ContractID); ok {
		return Verdict{
			InSet: true, Basis: BasisCuratedContract,
			AnchorClass: b.Class, Recognition: recognition,
		}
	}
	// The oracle arm carries no class (a feed names no classification). Unreachable under
	// arm 2, which requires a binding; left ungated so the fact is not stated twice.
	if isOracleRWACode(c.Symbol) {
		return Verdict{InSet: true, Basis: BasisContractOracleFeed, Recognition: recognition}
	}
	return Verdict{Reject: RejectNoContractBasis}
}

// contractRecognitionOf returns exactly one of the recognition source or the refusal; the scam check has already run. Arm 1 is tried
// first (stronger row); arm 2 may rescue an untagged directory entry. Refusals go most-specific-first: untagged entry, outage, whichever
// arm-2 half answered, then nobody named it.
func contractRecognitionOf(c ContractCandidate) (recognition, reject string) {
	_, bound := contractInstrumentOf(c.ContractID)
	listed := c.ListingAvailable && c.ListingNamed

	// Arm 1: an address-level, reviewed third-party identity directory admits alone.
	if c.DirectoryNamed && HasContractRecognitionTag(c.DirectoryTags) {
		return RecognitionCuratedDirectory, ""
	}
	// Arm 2: two sources that do not read each other, admitting only together.
	if listed && bound {
		return RecognitionListingCorroborated, ""
	}

	switch {
	case c.DirectoryNamed:
		return "", RejectContractNoTag
	case !c.ListingAvailable && bound:
		return "", RejectContractListingUnavailable
	case c.ListingNamed && c.ListingAvailable:
		return "", RejectContractListedNotCurated
	case bound:
		return "", RejectContractCuratedNotListed
	default:
		return "", RejectContractNotNamed
	}
}

// contractInstrument is one ADR-0040 curated binding: an address from a primary source (issuer docs or a signed statement, not an
// explorer), a falsifiable instrument name and an [anchorClasses] class. It never admits alone (arm 2's second half), so a bound address
// nobody else names is refused under [RejectContractCuratedNotListed].
type contractInstrument struct {
	// ContractID is matched exactly: a strkey is CRC-checked and case-significant.
	ContractID string
	// Instrument names the real-world instrument, for the reviewer.
	Instrument string
	// Class is the [anchorClasses] value.
	Class string
	// Feed, when set, is the ADR-0028 oracle feed whose value is one token of THIS contract; FeedEvidence names the
	// feed for this token and FeedVerifiedOn is the UTC date it was read there. Empty: no oracle values the contract.
	Feed, FeedEvidence, FeedVerifiedOn string
	// FeedSource is the one oracle Feed is read from ([FeedSource]).
	FeedSource string
	// ListingCorroborated marks a feed whose only check is the address's own listing price: with no usable listing price
	// its value is refused, not served unchecked.
	ListingCorroborated bool
}

// Spiko's tokenized money-market funds, addresses from github.com/spiko-tech/stellar-contracts
// address/production.json (reached from spiko.io), corroborated by on-chain metadata and a shared
// creator and wasm hash. SPKCC/eurSPKCC (crypto basis trade) stay unbound: no class fits.
const (
	spikoEUTBL    = "CBGV2QFQBBGEQRUKUMCPO3SZOHDDYO6SCP5CH6TW7EALKVHCXTMWDDOF"
	spikoUSTBL    = "CARUUX2FZNPH6DGJOEUFSIUQWYHNL5AVDV7PMVSHWL7OBYIBFC76F4TO"
	spikoUKTBL    = "CDT3KU6TQZNOHKNOHNAFFDQZDURVC3MSTL4ML7TUTZGNOPBZCLABP4FR"
	spikoEurUSTBL = "CCFIYXF32QI45KXO43J7XY3DMH6W6DKT7XFDEHA65UG4ONNPWBWR4YMA"
	spikoEurUKTBL = "CCPLGWIIZX6GUIV6JUWJBCGW3PB24ZTHKOVGQQNTTAZIJRRLFJ4PIUMZ"

	// Spiko Amundi Overnight Swap Fund share classes are `fund`: it holds equities but swaps
	// their return for the overnight rate, so `bond` and `stock` are both false.
	spikoEurSAFO = "CBOOCGZSVRSZFRE4U2NWR2B4RXYVJWRCBTGOUD2JPI2TDJPWMTJX7FZP"
	spikoSAFO    = "CDGSC6BA4TCAOVSFQCUEHDMOIIHYYVNYBT6YEARS4MX3ITAHUINVGQHX"
	spikoGbpSAFO = "CAGYRRKPFSWKM6SJOE4QAAVYMOSHMDS5WOQ4T5A2E6XNCU7LZZKUNQKP"
	spikoChfSAFO = "CAJD2IBSP7VO2VYJQUYJSOGPJINTUYV7MQITINXVPTIH3CCLCUENNMW4"
)

// Matrixdock's XAUm, one token per troy ounce of LGD gold. Address from the matrixdock.com/xaum
// product page; the wasm reproduces from github.com/Matrixdock-RWA/RWA-Contracts, and the
// listing names it (arm 2). `commodity`, not `fund`: a bearer claim on metal.
const matrixdockXAUM = "CC2RBGYNCFBCVENIDL5BFBWPH4OUZM2UA3OD2K2N54GLMWCC4KWPVAGO"

// Centrifuge deRWA wrappers of two Anemoy funds, addresses from centrifuge.io's SEP-1
// `contract` fields. Both `bond` (T-Bills; AAA CLO debt). The underlying JTRSY/JAAA
// contracts stay unbound so one holding is not counted twice.
const (
	centrifugeDeJTRSY = "CBI7UCH5KGSVQRO5H4SUCZUTZABCITZLRHQQZTWL2TK4RZ72TAR6IHRV"
	centrifugeDeJAAA  = "CC64WBDGS6QQP22QTTIACYIXT3WF7BBQEYOQPLTP7GTKYY7PZ74QYGSL"
)

// contractInstruments is the curated set; see [contractInstrument]. Unminted addresses are bound
// anyway: the evidence is per address, so the day one mints it is already named.
var contractInstruments = []contractInstrument{
	{ContractID: spikoEUTBL, Instrument: "Spiko EU T-Bills Money Market Fund (EUTBL)", Class: "bond"},
	{ContractID: spikoUSTBL, Instrument: "Spiko US T-Bills Money Market Fund (USTBL)", Class: "bond"},
	{ContractID: spikoUKTBL, Instrument: "Spiko UK T-Bills Money Market Fund (UKTBL)", Class: "bond"},
	{ContractID: spikoEurUSTBL, Instrument: "Spiko US T-Bills Money Market Fund, EUR share class (eurUSTBL)", Class: "bond"},
	{ContractID: spikoEurUKTBL, Instrument: "Spiko UK T-Bills Money Market Fund, EUR share class (eurUKTBL)", Class: "bond"},
	{ContractID: spikoEurSAFO, Instrument: "Spiko Amundi Overnight Swap Fund, EUR share class (eurSAFO)", Class: "fund"},
	{ContractID: spikoSAFO, Instrument: "Spiko Amundi Overnight Swap Fund, USD share class (SAFO)", Class: "fund"},
	{ContractID: spikoGbpSAFO, Instrument: "Spiko Amundi Overnight Swap Fund, GBP share class (gbpSAFO)", Class: "fund"},
	{ContractID: spikoChfSAFO, Instrument: "Spiko Amundi Overnight Swap Fund, CHF share class (chfSAFO)", Class: "fund"},
	// WEAKER: no Stellar market price corroborates the feed, so the listing bound is its only check (a gram/ounce slip).
	// Chainlink also publishes an XAUm reference rate; only RedStone's is read.
	{
		ContractID: matrixdockXAUM, Instrument: "Matrixdock Gold (XAUm)", Class: "commodity",
		Feed: "XAUm", FeedEvidence: redstoneStellarFeeds, FeedVerifiedOn: contractFeedReadOn, FeedSource: FeedSourceRedStone,
		ListingCorroborated: true,
	},
	// Each deRWA feed agrees with its token's own Stellar market price to within about 1%.
	{
		ContractID: centrifugeDeJTRSY, Instrument: "Janus Henderson Anemoy Treasury Fund, Centrifuge deRWA token (deJTRSY)", Class: "bond",
		Feed: "deJTRSY", FeedEvidence: redstoneStellarFeeds, FeedVerifiedOn: contractFeedReadOn, FeedSource: FeedSourceRedStone,
	},
	{
		ContractID: centrifugeDeJAAA, Instrument: "Janus Henderson Anemoy AAA CLO Fund, Centrifuge deRWA token (deJAAA)", Class: "bond",
		Feed: "deJAAA", FeedEvidence: redstoneStellarFeeds, FeedVerifiedOn: contractFeedReadOn, FeedSource: FeedSourceRedStone,
	},
}

// redstoneStellarFeeds lists RedStone's Stellar mainnet push feeds, XAUm, deJTRSY and deJAAA among them; each is the
// issuer-reported value of one token (`<CODE>_FUNDAMENTAL/USD`), the instrument the bound contract issues.
const (
	redstoneStellarFeeds = "https://developers.stellar.org/docs/data/oracles/oracle-providers"
	contractFeedReadOn   = "2026-11-29"
)

// ContractFeed is the oracle binding of one contract address.
type ContractFeed struct {
	Feed, Source        string
	ListingCorroborated bool
}

// ContractInstrumentFeed returns the oracle feed bound to this exact contract address; a contract naming itself after a
// feed is not bound by its symbol.
func ContractInstrumentFeed(contractID string) (ContractFeed, bool) {
	b, ok := contractInstrumentOf(contractID)
	if !ok || b.Feed == "" {
		return ContractFeed{}, false
	}
	return ContractFeed{Feed: b.Feed, Source: b.FeedSource, ListingCorroborated: b.ListingCorroborated}, true
}

// ContractInstrumentClass reports whether a curated binding may carry this class; it backs the guard on the hand-maintained contractInstruments literal.
func ContractInstrumentClass(class string) bool {
	_, ok := contractAnchorClasses[strings.ToLower(strings.TrimSpace(class))]
	return ok
}

// contractInstrumentOf returns the curated binding for a contract, if
// any. Exact match on the address.
func contractInstrumentOf(contractID string) (contractInstrument, bool) {
	id := strings.TrimSpace(contractID)
	for _, b := range contractInstruments {
		if b.ContractID == id {
			return b, true
		}
	}
	return contractInstrument{}, false
}

// ContractInstrumentBinding is one curated contract binding projected for the wire.
type ContractInstrumentBinding struct {
	ContractID string
	Instrument string
	Class      string

	Feed, FeedEvidence, FeedVerifiedOn string
	FeedSource                         string
	ListingCorroborated                bool
}

// ContractInstrumentBindings returns the curated set in a stable order for audit.
func ContractInstrumentBindings() []ContractInstrumentBinding {
	out := make([]ContractInstrumentBinding, 0, len(contractInstruments))
	for _, b := range contractInstruments {
		out = append(out, ContractInstrumentBinding(b))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ContractID < out[j].ContractID })
	return out
}

// CouldQualifyContract is CouldQualify's contract counterpart: a pre-filter before the metadata read, never a decision.
func CouldQualifyContract(contractID, symbol string) bool {
	if _, ok := contractInstrumentOf(contractID); ok {
		return true
	}
	return isOracleRWACode(symbol)
}
