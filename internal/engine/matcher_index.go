package engine

import (
	"math"
	"sort"
	"strings"
	"time"

	"github.com/kingsleyonoh/transaction-reconciliation-engine/internal/domain"
)

type currencyAmountKey struct {
	currency  string
	absAmount int64
}

type currencyDayKey struct {
	currency string
	day      int64
}

type amountIndexedTx struct {
	absAmount int64
	idx       int
}

// ledgerIndex pre-indexes ledger transactions once per reconciliation run so matching
// avoids O(N*M) brute-force scans and per-transaction candidate slice copying.
type ledgerIndex struct {
	txns    []domain.Transaction
	matched []bool

	// Rule inspection derived from the Scorer.
	scorer          *Scorer
	hasCustomRules  bool
	exactRule       *ExactMatchRule
	amountDateRules []*AmountDateMatchRule
	refRule         *ReferenceMatchRule
	fuzzyRules      []*FuzzyAmountMatchRule

	// Exact + AmountDate index: (UPPER(currency), abs(amount)) -> ascending tx indices.
	byCurrencyAmount map[currencyAmountKey][]int

	// FuzzyAmount index: (UPPER(currency), UTC day bucket) -> sorted by absAmount asc, idx asc.
	byCurrencyDay map[currencyDayKey][]amountIndexedTx

	// ReferenceMatchRule precomputed lowercase text + zero-alloc [3]byte trigram indices.
	lgExtLower     []string
	lgDescLower    []string
	lgDescTrigrams map[[3]byte][]int
	lgExtByPrefix3 map[[3]byte][]int
	shortLgExt     []int
}

func newLedgerIndex(txns []domain.Transaction, scorer *Scorer) *ledgerIndex {
	idx := &ledgerIndex{
		txns:    txns,
		matched: make([]bool, len(txns)),
		scorer:  scorer,
	}

	// Inspect scorer rules to enable indexed fast paths while staying 100%
	// compatible with custom MatchRule implementations.
	for _, rule := range scorer.rules {
		switch r := rule.(type) {
		case *ExactMatchRule:
			if idx.exactRule == nil {
				idx.exactRule = r
			}
		case *AmountDateMatchRule:
			idx.amountDateRules = append(idx.amountDateRules, r)
		case *ReferenceMatchRule:
			if idx.refRule == nil {
				idx.refRule = r
			}
		case *FuzzyAmountMatchRule:
			idx.fuzzyRules = append(idx.fuzzyRules, r)
		default:
			idx.hasCustomRules = true
		}
	}

	if idx.hasCustomRules || len(txns) == 0 {
		return idx
	}

	needExactOrAmountDate := (idx.exactRule != nil && 1.0 >= scorer.minConfidence) ||
		(len(idx.amountDateRules) > 0 && 0.90 >= scorer.minConfidence)
	needRef := idx.refRule != nil && 0.80 >= scorer.minConfidence
	needFuzzy := len(idx.fuzzyRules) > 0 && 0.75 >= scorer.minConfidence

	if needExactOrAmountDate {
		idx.byCurrencyAmount = make(map[currencyAmountKey][]int, len(txns))
	}
	if needFuzzy {
		idx.byCurrencyDay = make(map[currencyDayKey][]amountIndexedTx)
	}
	if needRef {
		idx.lgExtLower = make([]string, len(txns))
		idx.lgDescLower = make([]string, len(txns))
		idx.lgDescTrigrams = make(map[[3]byte][]int)
		idx.lgExtByPrefix3 = make(map[[3]byte][]int)
	}

	for i := range txns {
		tx := &txns[i]
		cur := strings.ToUpper(tx.Currency)
		absAmt := absInt64(tx.Amount)

		if needExactOrAmountDate {
			key := currencyAmountKey{currency: cur, absAmount: absAmt}
			idx.byCurrencyAmount[key] = append(idx.byCurrencyAmount[key], i)
		}

		if needFuzzy {
			dKey := currencyDayKey{currency: cur, day: dayBucket(tx.OccurredAt)}
			idx.byCurrencyDay[dKey] = append(idx.byCurrencyDay[dKey], amountIndexedTx{
				absAmount: absAmt,
				idx:       i,
			})
		}

		if needRef {
			ext := strings.ToLower(strings.TrimSpace(tx.ExternalID))
			desc := strings.ToLower(tx.Description)
			idx.lgExtLower[i] = ext
			idx.lgDescLower[i] = desc

			if len(ext) >= 3 {
				tri := [3]byte{ext[0], ext[1], ext[2]}
				idx.lgExtByPrefix3[tri] = append(idx.lgExtByPrefix3[tri], i)
			} else if len(ext) > 0 {
				idx.shortLgExt = append(idx.shortLgExt, i)
			}

			for p := 0; p+3 <= len(desc); p++ {
				tri := [3]byte{desc[p], desc[p+1], desc[p+2]}
				list := idx.lgDescTrigrams[tri]
				// Since i is strictly ascending, checking the tail deduplicates per tx in O(1).
				if len(list) == 0 || list[len(list)-1] != i {
					idx.lgDescTrigrams[tri] = append(list, i)
				}
			}
		}
	}

	if needFuzzy {
		for k := range idx.byCurrencyDay {
			bucket := idx.byCurrencyDay[k]
			sort.Slice(bucket, func(a, b int) bool {
				if bucket[a].absAmount != bucket[b].absAmount {
					return bucket[a].absAmount < bucket[b].absAmount
				}
				return bucket[a].idx < bucket[b].idx
			})
			idx.byCurrencyDay[k] = bucket
		}
	}

	return idx
}

// FindBest returns the highest-confidence unmatched ledger transaction for gw
// along with its index in txns, or (-1, false) if none meets minConfidence.
func (idx *ledgerIndex) FindBest(gw domain.Transaction) (ScoredMatch, int, bool) {
	if len(idx.txns) == 0 {
		return ScoredMatch{}, -1, false
	}

	if idx.hasCustomRules {
		return idx.findBestLinear(gw)
	}

	// Standard rule tiers in strictly descending confidence order:
	// 1. ExactMatchRule (1.00)
	if idx.exactRule != nil && 1.0 >= idx.scorer.minConfidence {
		if sm, pos, ok := idx.findExact(gw); ok {
			return sm, pos, true
		}
	}

	// 2. AmountDateMatchRule (0.90)
	if len(idx.amountDateRules) > 0 && 0.90 >= idx.scorer.minConfidence {
		if sm, pos, ok := idx.findAmountDate(gw); ok {
			return sm, pos, true
		}
	}

	// 3. ReferenceMatchRule (0.80)
	if idx.refRule != nil && 0.80 >= idx.scorer.minConfidence {
		if sm, pos, ok := idx.findReference(gw); ok {
			return sm, pos, true
		}
	}

	// 4. FuzzyAmountMatchRule (0.75)
	if len(idx.fuzzyRules) > 0 && 0.75 >= idx.scorer.minConfidence {
		if sm, pos, ok := idx.findFuzzyAmount(gw); ok {
			return sm, pos, true
		}
	}

	return ScoredMatch{}, -1, false
}

// MarkMatched marks the ledger transaction at pos as consumed so it cannot match again.
func (idx *ledgerIndex) MarkMatched(pos int) {
	if pos >= 0 && pos < len(idx.matched) {
		idx.matched[pos] = true
	}
}

// IsMatched reports whether the ledger transaction at pos has been matched.
func (idx *ledgerIndex) IsMatched(pos int) bool {
	return pos >= 0 && pos < len(idx.matched) && idx.matched[pos]
}

func (idx *ledgerIndex) findExact(gw domain.Transaction) (ScoredMatch, int, bool) {
	key := currencyAmountKey{
		currency:  strings.ToUpper(gw.Currency),
		absAmount: absInt64(gw.Amount),
	}
	for _, pos := range idx.byCurrencyAmount[key] {
		if idx.matched[pos] {
			continue
		}
		cand := idx.exactRule.Evaluate(gw, idx.txns[pos])
		if cand.Matched {
			return toScoredMatch(gw.ID, idx.txns[pos].ID, cand), pos, true
		}
	}
	return ScoredMatch{}, -1, false
}

func (idx *ledgerIndex) findAmountDate(gw domain.Transaction) (ScoredMatch, int, bool) {
	key := currencyAmountKey{
		currency:  strings.ToUpper(gw.Currency),
		absAmount: absInt64(gw.Amount),
	}
	for _, pos := range idx.byCurrencyAmount[key] {
		if idx.matched[pos] {
			continue
		}
		for _, rule := range idx.amountDateRules {
			cand := rule.Evaluate(gw, idx.txns[pos])
			if cand.Matched {
				return toScoredMatch(gw.ID, idx.txns[pos].ID, cand), pos, true
			}
		}
	}
	return ScoredMatch{}, -1, false
}

func (idx *ledgerIndex) findReference(gw domain.Transaction) (ScoredMatch, int, bool) {
	gwExt := strings.ToLower(strings.TrimSpace(gw.ExternalID))
	gwDesc := strings.ToLower(gw.Description)

	bestPos := -1

	// Direction A: gwExt appears in lg.Description
	if len(gwExt) >= 3 {
		// Pick the rarest trigram in gwExt (sample start, middle, end) for minimal scan.
		triStart := [3]byte{gwExt[0], gwExt[1], gwExt[2]}
		shortest := idx.lgDescTrigrams[triStart]

		if len(gwExt) > 3 {
			mid := (len(gwExt) - 3) / 2
			triMid := [3]byte{gwExt[mid], gwExt[mid+1], gwExt[mid+2]}
			if cand := idx.lgDescTrigrams[triMid]; len(cand) < len(shortest) {
				shortest = cand
			}
			end := len(gwExt) - 3
			triEnd := [3]byte{gwExt[end], gwExt[end+1], gwExt[end+2]}
			if cand := idx.lgDescTrigrams[triEnd]; len(cand) < len(shortest) {
				shortest = cand
			}
		}

		for _, pos := range shortest {
			if idx.matched[pos] {
				continue
			}
			if strings.Contains(idx.lgDescLower[pos], gwExt) {
				bestPos = pos
				break // posting list is sorted ascending by pos
			}
		}
	} else if len(gwExt) > 0 {
		for pos := range idx.txns {
			if idx.matched[pos] {
				continue
			}
			if strings.Contains(idx.lgDescLower[pos], gwExt) {
				bestPos = pos
				break
			}
		}
	}

	// Direction B: lg.ExternalID appears in gw.Description
	if len(gwDesc) >= 3 && len(idx.lgExtByPrefix3) > 0 {
		for p := 0; p+3 <= len(gwDesc); p++ {
			tri := [3]byte{gwDesc[p], gwDesc[p+1], gwDesc[p+2]}
			list := idx.lgExtByPrefix3[tri]
			for _, pos := range list {
				if bestPos != -1 && pos >= bestPos {
					break // posting list is sorted ascending
				}
				if idx.matched[pos] {
					continue
				}
				if strings.Contains(gwDesc, idx.lgExtLower[pos]) {
					bestPos = pos
					break
				}
			}
		}
	}

	if len(gwDesc) > 0 && len(idx.shortLgExt) > 0 {
		for _, pos := range idx.shortLgExt {
			if bestPos != -1 && pos >= bestPos {
				break
			}
			if idx.matched[pos] {
				continue
			}
			if strings.Contains(gwDesc, idx.lgExtLower[pos]) {
				bestPos = pos
				break
			}
		}
	}

	if bestPos == -1 {
		return ScoredMatch{}, -1, false
	}

	cand := MatchCandidate{
		Matched:    true,
		Confidence: 0.80,
		MatchType:  domain.MatchTypeReference,
		MatchRule:  idx.refRule.Name(),
	}
	return toScoredMatch(gw.ID, idx.txns[bestPos].ID, cand), bestPos, true
}

func (idx *ledgerIndex) findFuzzyAmount(gw domain.Transaction) (ScoredMatch, int, bool) {
	cur := strings.ToUpper(gw.Currency)
	gwDay := dayBucket(gw.OccurredAt)
	gwAbs := absInt64(gw.Amount)
	maxAmt := math.Max(float64(gwAbs), 1)

	bestPos := -1
	var bestCand MatchCandidate

	for _, rule := range idx.fuzzyRules {
		delta := maxAmt * rule.amtTolerance
		lowFloat := math.Floor(float64(gwAbs) - delta)
		var low int64
		switch {
		case lowFloat <= 0:
			low = 0
		case lowFloat >= float64(math.MaxInt64):
			low = math.MaxInt64
		default:
			low = int64(lowFloat)
		}

		highFloat := math.Ceil(float64(gwAbs) + delta)
		var high int64
		if highFloat >= float64(math.MaxInt64) {
			high = math.MaxInt64
		} else {
			high = int64(highFloat)
		}

		for d := gwDay - int64(rule.dateTolDays); d <= gwDay+int64(rule.dateTolDays); d++ {
			bucket := idx.byCurrencyDay[currencyDayKey{currency: cur, day: d}]
			if len(bucket) == 0 {
				continue
			}

			start := sort.Search(len(bucket), func(i int) bool {
				return bucket[i].absAmount >= low
			})
			for i := start; i < len(bucket) && bucket[i].absAmount <= high; i++ {
				pos := bucket[i].idx
				if idx.matched[pos] {
					continue
				}
				if bestPos != -1 && pos >= bestPos {
					continue
				}
				cand := rule.Evaluate(gw, idx.txns[pos])
				if cand.Matched {
					bestPos = pos
					bestCand = cand
				}
			}
		}
	}

	if bestPos == -1 {
		return ScoredMatch{}, -1, false
	}
	return toScoredMatch(gw.ID, idx.txns[bestPos].ID, bestCand), bestPos, true
}

// findBestLinear is the zero-allocation fallback when custom MatchRule implementations are present.
func (idx *ledgerIndex) findBestLinear(gw domain.Transaction) (ScoredMatch, int, bool) {
	var best ScoredMatch
	bestPos := -1

	for i := range idx.txns {
		if idx.matched[i] {
			continue
		}
		sm, ok := idx.scorer.Score(gw, idx.txns[i])
		if !ok {
			continue
		}
		if bestPos == -1 || sm.Confidence > best.Confidence {
			best = sm
			bestPos = i
		}
	}

	if bestPos == -1 {
		return ScoredMatch{}, -1, false
	}
	return best, bestPos, true
}

func dayBucket(t time.Time) int64 {
	return t.Truncate(24*time.Hour).Unix() / 86400
}

func toScoredMatch(gwID, lgID string, cand MatchCandidate) ScoredMatch {
	return ScoredMatch{
		GatewayTxID: gwID,
		LedgerTxID:  lgID,
		Confidence:  cand.Confidence,
		MatchType:   cand.MatchType,
		MatchedBy:   classifyMatchedBy(cand.Confidence),
		MatchRule:   cand.MatchRule,
	}
}
