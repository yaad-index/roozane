// Package aggregate is layer 2: the only layer with a brain, and stiff by
// design (ADR-0001 §3).
//
// It runs in two passes (ADR-0005). ENRICH reads each of the day's items once
// and records a neutral summary, tags, a category and a generic salience score
// — "is this substantive at all", never "does this reader care". SELECT then
// runs once per edition, narrowing by that edition's source list and judging
// the enriched summaries against that edition's own relevance profile, and
// writes that edition's digest.
//
// The split is what lets many audiences share one pool: because the per-item
// pass carries no audience, its result is the same for everybody, so it is paid
// for once and cached on the item filename alone. It also removes a leak by
// construction rather than by defending against one — with no audience in the
// per-item record, no private reasoning can reach a public digest.
//
// Two properties remain load-bearing and are enforced here rather than left to
// the prompt: suppression is the default, and an edition where nothing clears
// the bar produces an explicit empty digest rather than filler.
package aggregate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/yaad-index/roozane/internal/collect"
	"github.com/yaad-index/roozane/internal/config"
	"github.com/yaad-index/roozane/internal/llm"
	"github.com/yaad-index/roozane/internal/store"
)

// Schema versions for the two files this package owns. ADR-0002 requires the
// digest to carry one from day one, since sinks depend on its shape.
//
// stateSchema is 2 because state.json now records a neutral enrichment where it
// used to record a per-reader judgement. The two are not convertible — the old
// record answers "does this reader care", which the new one deliberately never
// asks — so the existing schema-mismatch path starts the day fresh rather than
// relabelling one as the other. That costs one re-enriched day, not a converter.
//
// DigestSchema is 6 because each digest item now carries the neutral pass's
// summary, so a consumer is told what an item says and not only why this
// edition chose it. Earlier it gained a note for when its subject-share ceiling
// could not be applied, each item's title in the edition's
// language alongside the publisher's original, and a note for when that
// rendering could not be done. Earlier it gained the count of items its edition
// never managed to ask about, the edition it was written for, and the collection
// outcomes of the sources that edition drew on. All are additive, so an existing
// reader keeps working — but a version whose shape has changed underneath it
// tells a reader nothing, which is the whole job of carrying one.
const (
	DigestSchema = 6
	stateSchema  = 2

	// enrichPromptVersion is bumped whenever the enrichment prompt changes in a
	// way that would produce a different result. It is recorded alongside the
	// model so a cached enrichment can be invalidated by either: the cache key
	// is the item, but the cache's validity depends on what produced it.
	enrichPromptVersion = 1
)

// Per-item outcomes recorded in state.json. Enrichment is audience-agnostic, so
// there is no "relevant" or "suppressed" here any more — whether an item is
// wanted is a question only an edition can ask, and it is asked in the select
// pass, which writes no per-item state.
const (
	StatusEnriched = "enriched"
	StatusFailed   = "failed"
)

// Local aliases so the prompt builders read in this package's own terms and do
// not have to care which client type is underneath.
type llmMessages = llm.Message

const (
	roleSystem = llm.RoleSystem
	roleUser   = llm.RoleUser
)

// Enrichment is the neutral pass's reading of one item. Nothing in it refers to
// a reader: Salience is "is this substantive at all", never "does this reader
// care", which is what makes the same record correct for every edition.
type Enrichment struct {
	Summary  string   `json:"summary"`
	Points   []string `json:"points"`
	Tags     []string `json:"tags"`
	Category string   `json:"category"`
	Salience float64  `json:"salience"`
}

// Selection is one edition's verdict on one enriched item. It is deliberately
// not recorded in state.json: it is per (item, edition), and putting an audience
// dimension into the per-item record is exactly what the neutral pass exists to
// avoid.
type Selection struct {
	Selected bool    `json:"selected"`
	Score    float64 `json:"score"`
	Reason   string  `json:"reason"`
}

// enrichedItem pairs an item with its neutral reading, which is what a
// selection pass sees instead of the full item.
type enrichedItem struct {
	Item       store.StoredItem
	Enrichment Enrichment
}

// selectedItem is an enriched item one edition chose, with that edition's
// reasoning attached.
type selectedItem struct {
	Item       store.StoredItem
	Enrichment Enrichment
	Selection  Selection

	// TitleTranslated is Item.Title in this edition's language, empty when the
	// edition names no language, when the title was already in it, or when the
	// title pass failed. All three mean the same thing to a reader — use the
	// original — which is why they share one representation.
	TitleTranslated string
}

// ItemState is one item's line in the day's bookkeeping. Keeping the enrichment
// itself here is what makes a re-run resume rather than re-pay, and keeping it
// audience-free is what lets every edition reuse the one record.
type ItemState struct {
	Status string    `json:"status"`
	Model  string    `json:"model,omitempty"`
	Usage  llm.Usage `json:"usage"`
	Error  string    `json:"error,omitempty"`

	// PromptVersion records which enrichment prompt produced this result, so a
	// changed prompt invalidates the cache as surely as a changed model does.
	// Without it a prompt edit would be silently served stale results forever,
	// which is worse than a model change because nothing about the config looks
	// different.
	PromptVersion int `json:"prompt_version,omitempty"`

	Enrichment *Enrichment `json:"enrichment,omitempty"`
}

// State is `days/<day>/state.json` (ADR-0002 §5).
type State struct {
	Schema    int                  `json:"schema"`
	Day       string               `json:"day"`
	UpdatedAt string               `json:"updated_at"`
	Items     map[string]ItemState `json:"items"`
}

// DigestItem is one entry in the structured digest a sink consumes.
type DigestItem struct {
	Source string `json:"source"`
	URL    string `json:"url,omitempty"`

	// Title is the headline as its publisher wrote it, in whatever language they
	// wrote it in. It is never overwritten by a translation: it is what the
	// reader finds on the page at URL, and a reader who follows a link to a
	// different headline than the one they read has been handed a worse
	// artifact, not a better one.
	Title string `json:"title,omitempty"`

	// TitleTranslated is Title in the edition's language. It is absent when the
	// edition names no language and when the title was already in it, so a
	// consumer's rule is the same in every case: show TitleTranslated if it is
	// there, otherwise Title.
	TitleTranslated string `json:"title_translated,omitempty"`

	// Summary is what the item says, from the neutral pass. It is the only
	// field here that describes the item rather than this edition's handling of
	// it: Reason is why this edition picked it and Points are isolated facts
	// the enrich pass was free to return none of, so without Summary an item
	// carrying no hard numbers reaches a consumer as a headline and a
	// justification for it.
	//
	// It is safe to put in every edition's digest precisely because the enrich
	// pass is given no profile and no reader — the record is cached per item and
	// served to all of them, which is what makes it shareable where Reason is
	// not.
	//
	// No omitempty: a parsed enrichment always carries a summary (parseEnrichment
	// rejects one that does not), so an absent key would mean a digest written
	// before this field existed, and that is worth being able to tell apart from
	// an item that somehow has nothing to say.
	Summary string `json:"summary"`

	Score    float64  `json:"score"`
	Reason   string   `json:"reason"`
	Points   []string `json:"points"`
	Tags     []string `json:"tags,omitempty"`
	Category string   `json:"category,omitempty"`
}

// Digest is `digests/<edition>/<day>.json`.
type Digest struct {
	Schema int    `json:"schema"`
	Day    string `json:"day"`

	// Edition names which audience this digest was written for. The path
	// already encodes it, but a sink and any tooling downstream receive the
	// document rather than its location, and a digest that cannot say which
	// edition it is cannot be told apart from another edition's once it has
	// been handed on.
	Edition string `json:"edition"`

	GeneratedAt string `json:"generated_at"`

	// Empty says a run happened and nothing cleared the bar. It is written
	// rather than implied by an absent file, so "quiet day" and "the aggregator
	// never ran" stay distinguishable (ADR-0002 §4).
	Empty bool `json:"empty"`

	// Unjudged counts items this edition admitted and then could not ask about,
	// because the selection call failed for them.
	//
	// 🚨 It is on the digest, not only in the report, because it is the one
	// number that changes what Empty MEANS. "Nothing cleared the bar" and
	// "nothing was asked" render identically in an empty digest and are
	// opposite facts — the first says the profile worked, the second says it
	// never ran. A reader holding only the digest cannot tell them apart
	// without this.
	Unjudged int `json:"unjudged,omitempty"`

	// TitlesFailed carries why the title pass could not be completed, when an
	// edition names a language and the rendering did not happen. Every item
	// below then carries its source title, exactly as it would on a day when
	// every publisher already wrote in the reader's language.
	//
	// 🚨 Those two days are the same document without this field, and they are
	// opposite facts: one says nothing needed doing, the other says the engine
	// tried and could not. Falling back to the original title is the right
	// behaviour — a digest in the wrong language beats no digest — but a silent
	// fallback deletes the only evidence that anything went wrong, which is how
	// this class of failure stays invisible for weeks.
	//
	// It carries the cause rather than a flag, on ADR-0005 §8's split: error
	// text belongs in the structured file where tooling reads it, and never in
	// the markdown.
	TitlesFailed string `json:"titles_failed,omitempty"`

	// BalanceFailed carries why the subject-share ceiling could not be applied,
	// when the edition configures one and the grouping pass did not produce a
	// usable partition. Every item this edition selected is then below, exactly
	// as on a day when no subject was over its share.
	//
	// 🚨 Those two days are the same document without this field, and they are
	// opposite facts: one says the ceiling looked and found nothing to trim, the
	// other says it never ran. Carrying the digest unbalanced is the right
	// behaviour — an unbalanced digest beats no digest, and it is what the
	// reader received before the ceiling existed — but a silent fallback deletes
	// the only evidence that the reader's own instruction went unenforced today.
	//
	// ⚠️ It is the mirror of the field this pass exists to make unnecessary. A
	// dropped item's absence is recorded per item in the report; a ceiling that
	// never ran drops nothing, so there is no per-item record to carry it and
	// the fact has nowhere else to live.
	//
	// Like TitlesFailed it carries the cause rather than a flag, on ADR-0005
	// §8's split: error text belongs in the structured file where tooling reads
	// it, never in the markdown.
	BalanceFailed string `json:"balance_failed,omitempty"`

	// Sources is what collection did today for the sources this edition drew
	// on, keyed by source id (ADR-0005 §8).
	//
	// It matters most when Items is empty. A narrow edition otherwise dilutes a
	// total upstream failure into something that reads exactly like a quiet
	// day: one source, that source down, nothing selected — indistinguishable
	// from one source that simply had nothing. It is carried on every digest
	// rather than only on empty ones, so the field's presence never has to be
	// interpreted as a signal in itself.
	//
	// This is the structural half of ADR-0005 §8's split: error text belongs
	// here, where sinks and tooling read it, and never in the markdown.
	Sources map[string]collect.SourceOutcome `json:"sources,omitempty"`

	Items []DigestItem `json:"items"`
}

// emptyDigestMarker is the human-readable counterpart of Empty. It states the
// outcome plainly: a reader who sees it knows the engine ran and found nothing,
// which is a correct result rather than a broken one.
const emptyDigestMarker = "_Nothing today cleared the relevance bar._"

// Completer is the piece of the LLM client this package needs. Narrow, so a
// test supplies a function rather than a server.
type Completer interface {
	Complete(ctx context.Context, req llm.Request) (llm.Response, error)
}

// Runner performs one aggregation pass over a day.
type Runner struct {
	cfg    *config.Config
	store  *store.Store
	client Completer
	log    *slog.Logger
	now    func() time.Time

	// salienceFloor defaults to the package constant. It is a field so the
	// mechanism can be exercised at all: with the constant at its conservative
	// 0, no valid salience is ever below it, and a check nothing can trip is a
	// check nothing can test.
	salienceFloor float64
}

// Option customises a Runner for tests.
type Option func(*Runner)

// WithClient replaces the completions client.
func WithClient(c Completer) Option { return func(r *Runner) { r.client = c } }

// WithClock replaces the wall clock, which stamps the digest.
func WithClock(now func() time.Time) Option { return func(r *Runner) { r.now = now } }

// WithLogger sets the logger.
func WithLogger(l *slog.Logger) Option { return func(r *Runner) { r.log = l } }

// WithSalienceFloor overrides the generic-salience bar. It exists so the floor's
// behaviour can be exercised while the shipped constant is 0, and so the run
// that eventually measures a real corpus can sweep candidate values without
// editing the source.
func WithSalienceFloor(floor float64) Option {
	return func(r *Runner) { r.salienceFloor = floor }
}

// NewRunner builds a Runner over a validated config. The credential is read
// from the environment variable the config names — never from the config.
func NewRunner(cfg *config.Config, opts ...Option) (*Runner, error) {
	r := &Runner{
		cfg:           cfg,
		store:         store.New(cfg.DataRootPath()),
		log:           slog.Default(),
		now:           time.Now,
		salienceFloor: salienceFloor,
	}
	for _, opt := range opts {
		opt(r)
	}

	if r.client == nil {
		key, err := cfg.APIKey()
		if err != nil {
			return nil, err
		}
		r.client = llm.New(cfg.Aggregator.BaseURL, key, cfg.Aggregator.RequestTimeout())
	}
	return r, nil
}

// salienceFloor is the generic-salience bar an enriched item must clear to be
// offered to any edition (ADR-0005 §1). It exists to drop obvious junk before
// selection, which is the one place per-edition cost comes down: selection runs
// per (item, edition), so an item dropped here is dropped once for every
// audience.
//
// 🚨 It is deliberately 0, which drops nothing.
//
// A floor is a claim about a scale, and the scale is introduced by this same
// change — so any number chosen now would be justified by seeming reasonable
// rather than by the items it removes, which is not a justification. Setting it
// needs the enricher run over a real day's corpus, sorted by salience, with the
// candidate floor judged by what it actually drops. That measurement cannot be
// made from the source tree; it needs a live deployment's items.
//
// The asymmetry says which way to be wrong meanwhile: a floor too low costs
// some selection work, a floor too high silently removes something the reader
// wanted, and that loss is invisible to them. So it starts at the conservative
// limit and pays the compute.
//
// The mechanism ships regardless, because ADR-0005 §7 requires "below the
// generic salience floor" to be a reportable absence reason — with the check in
// place, a badly chosen number later shows up as a count in the report instead
// of as items quietly missing.
const salienceFloor = 0.0

// Result reports what a pass did.
type Result struct {
	Day   string
	Items int

	Enriched int
	Failed   int
	Reused   int // answered from state instead of a new call

	// BelowFloor counts items enriched successfully but held back from every
	// edition by salienceFloor.
	BelowFloor int

	Usage llm.Usage

	// Editions reports each edition's selection pass, in edition-id order.
	Editions []EditionResult
}

// Unjudged totals the candidates no edition could ask about, across every
// edition this run wrote.
//
// 🚨 A caller deciding an exit status must consult this as well as Failed,
// which counts the enrichment pass alone. A selection failure no longer
// propagates as an error now that one bad reply costs one item instead of the
// whole edition — so a run can lose items to it while every other number on the
// summary line reads clean. That combination is the defect this exists to stop
// recurring, not a hypothetical.
func (r Result) Unjudged() int {
	n := 0
	for _, e := range r.Editions {
		n += e.Unjudged
	}
	return n
}

// EditionResult is one edition's outcome for the day.
type EditionResult struct {
	ID string

	// Candidates is how many enriched items this edition's source list admitted
	// and the salience floor let through — what it actually chose from.
	Candidates int
	Selected   int

	// Unjudged counts candidates whose selection call could not be completed,
	// so they were never judged either way. They are neither selected nor
	// passed over, and a caller that treats Candidates-Selected as "rejected"
	// will be wrong by exactly this number.
	Unjudged int

	// Empty says this edition ran and selected nothing, which is a correct
	// outcome rather than a failure (ADR-0002 §4).
	//
	// ⚠️ Empty and Unjudged are independent, and an edition can be both. Empty
	// alone must never be read as "a quiet day": if every candidate's selection
	// failed, nothing was selected because nothing was asked, which is the
	// opposite of the profile finding nothing to match.
	Empty bool

	// TitlesFailed says this edition's titles could not be put into its
	// configured language, so the digest carries them as published. The digest
	// itself was written and delivered: this is a degraded edition, not a failed
	// one, and it deliberately does not count towards the run's failures.
	TitlesFailed bool

	// BalanceFailed says this edition configures a subject share and the ceiling
	// could not be applied, so the digest carries every selected item. Degraded
	// in the same way and for the same reason as TitlesFailed: the reader gets
	// the digest they used to get, and the run says the instruction went
	// unenforced rather than letting a full digest imply a balanced one.
	BalanceFailed bool

	// Dropped counts items this edition selected and then removed to keep one
	// subject from crowding out the others (ADR-0007). Each one is a named
	// absence in the report; this is the total, for a run summary that would
	// otherwise show Selected falling with no reason attached.
	Dropped int

	Usage llm.Usage
}

// Run aggregates one day.
//
// A failing item is recorded and skipped rather than aborting: one item the
// model could not judge must not cost the reader the rest of the digest. The
// pass still reports the failure count so a caller can exit non-zero.
func (r *Runner) Run(ctx context.Context, day time.Time) (Result, error) {
	result := Result{Day: store.Day(day)}

	items, err := r.store.ReadItems(day)
	if err != nil {
		return result, fmt.Errorf("read items: %w", err)
	}
	result.Items = len(items)

	state := r.loadState(day)

	ledger := newSpendLedger()
	report := Report{Sources: r.loadCollectedOutcomes(day), Silence: r.sourceSilence(day)}

	// Pass one: enrich every item once, for nobody in particular.
	var enriched []enrichedItem
	var belowFloor []enrichedItem
	for _, item := range items {
		outcome, prior, err := r.enrich(ctx, item, state, ledger)
		if err != nil {
			result.Failed++
			state.Items[item.Filename] = ItemState{
				Status:        StatusFailed,
				Model:         r.cfg.Aggregator.Models.Item,
				PromptVersion: enrichPromptVersion,
				Error:         err.Error(),
			}
			report.Items = append(report.Items, ReportItem{
				Item:   item.Filename,
				Source: item.Source,
				Title:  item.Title,
				Status: StatusFailed,
				Error:  err.Error(),
			})
			r.log.Error("item enrichment failed", "item", item.Filename, "error", err)
			continue
		}
		if prior {
			result.Reused++
		} else {
			addUsage(&result.Usage, outcome.usage)
		}
		result.Enriched++

		record := outcome.enrichment
		state.Items[item.Filename] = ItemState{
			Status:        StatusEnriched,
			Model:         r.cfg.Aggregator.Models.Item,
			PromptVersion: enrichPromptVersion,
			Usage:         outcome.usage,
			Enrichment:    &record,
		}

		report.Items = append(report.Items, ReportItem{
			Item:     item.Filename,
			Source:   item.Source,
			Title:    item.Title,
			Status:   StatusEnriched,
			Tags:     record.Tags,
			Category: record.Category,
			Salience: record.Salience,
		})

		if record.Salience < r.salienceFloor {
			result.BelowFloor++
			belowFloor = append(belowFloor, enrichedItem{Item: item, Enrichment: record})
			continue
		}
		enriched = append(enriched, enrichedItem{Item: item, Enrichment: record})
	}

	// Enrichment is saved before any selection runs. It was paid for, it is
	// audience-free, and a later edition failing must not cost it — otherwise
	// one broken profile makes every item be re-read on the next pass.
	r.saveState(day, state)

	// Pass two: select and write once per edition. An edition that fails does
	// not take the others down with it — its digest is the one lost, and the
	// error is reported after the rest have been written.
	var problems []error

	for _, id := range sortedEditionIDs(r.cfg.Editions) {
		edition := r.cfg.Editions[id]
		editionResult, editionReport, err := r.runEdition(ctx, day, id, edition, enriched, belowFloor, report.Sources, ledger)
		result.Editions = append(result.Editions, editionResult)
		report.Editions = append(report.Editions, editionReport)
		addUsage(&result.Usage, editionResult.Usage)
		if err != nil {
			problems = append(problems, fmt.Errorf("edition %q: %w", id, err))
			r.log.Error("edition failed", "edition", id, "error", err)
			continue
		}
		r.log.Info("digest written",
			"day", result.Day, "edition", id,
			"candidates", editionResult.Candidates, "selected", editionResult.Selected,
			"unjudged", editionResult.Unjudged, "empty", editionResult.Empty)
	}

	// The report comes last, always. It describes what the editions selected,
	// which is the one ordering this design imposes.
	report.Spend, report.UnpricedModels = ledger.priced(r.cfg.Aggregator.Prices)
	if err := r.writeReport(day, report); err != nil {
		// The digests are written and correct; losing the report costs
		// telemetry, not the day's output. Same trade as a failed retention
		// sweep, and reported the same way rather than swallowed.
		problems = append(problems, err)
		r.log.Error("could not write the daily report", "error", err)
	}

	// unjudged is carried here because `failed` counts the enrichment pass
	// alone. A run that lost items in selection still reports failed=0, so a
	// summary without this number reads as a clean run on exactly the days it
	// is least entitled to.
	r.log.Info("aggregation complete",
		"day", result.Day, "items", result.Items, "enriched", result.Enriched,
		"failed", result.Failed, "unjudged", result.Unjudged(), "reused", result.Reused,
		"below_floor", result.BelowFloor, "editions", len(result.Editions))

	return result, errors.Join(problems...)
}

// runEdition performs one edition's selection pass and writes its digest.
func (r *Runner) runEdition(ctx context.Context, day time.Time, id string, edition config.Edition,
	enriched, belowFloor []enrichedItem, collected map[string]collect.SourceOutcome, ledger *spendLedger,
) (EditionResult, ReportEdition, error) {
	editionResult := EditionResult{ID: id}
	editionReport := ReportEdition{ID: id}

	// Every enriched item this edition does not carry gets a reason, including
	// the ones stopped before the edition ever saw them. ADR-0005 §7 reserves
	// "no reason at all" for items that never entered the pipeline, so an item
	// that did enter and then disappears from the accounting is the one outcome
	// this section must not produce.
	//
	// The source list is checked against BOTH pools. Checking it only against
	// the above-floor pool left an item that was both below the floor and out
	// of scope with no reason at all, while an identical above-floor item got
	// one — an asymmetry that is dormant only because the shipped floor is 0.
	for _, excluded := range excludedBySources(enriched, edition) {
		editionReport.Absent = append(editionReport.Absent, ReportAbsence{
			Item: excluded.Item.Filename, Source: excluded.Item.Source, Reason: ReasonNotInSources,
		})
	}
	for _, excluded := range excludedBySources(belowFloor, edition) {
		// Out of scope AND below the floor: both are true, and the source list
		// is the one reported. It is the answer scoped to this edition — the
		// item was never in its pool — where the floor is a global setting whose
		// effect is already visible per item in the report's item list. Naming
		// the floor here would tell a narrow edition's reader about a source
		// they do not draw on.
		editionReport.Absent = append(editionReport.Absent, ReportAbsence{
			Item: excluded.Item.Filename, Source: excluded.Item.Source, Reason: ReasonNotInSources,
		})
	}
	for _, held := range admittedBySources(belowFloor, edition) {
		editionReport.Absent = append(editionReport.Absent, ReportAbsence{
			Item: held.Item.Filename, Source: held.Item.Source, Reason: ReasonBelowFloor,
		})
	}

	profilePath, ok := r.cfg.EditionProfilePath(id)
	if !ok {
		// Unreachable through Load, which materialises every edition it
		// validates. Reported rather than ignored so a hand-built Config fails
		// loudly instead of writing a digest judged against nothing.
		err := fmt.Errorf("no profile for edition %q", id)
		editionReport.Failed = err.Error()
		return editionResult, editionReport, err
	}
	profile, err := readProfile(profilePath)
	if err != nil {
		editionReport.Failed = err.Error()
		return editionResult, editionReport, err
	}

	candidates := admittedBySources(enriched, edition)
	editionResult.Candidates = len(candidates)
	editionReport.Candidates = len(candidates)

	var selected []selectedItem
	for _, candidate := range candidates {
		selection, usage, err := r.selectItem(ctx, profile, candidate, ledger)
		addUsage(&editionResult.Usage, usage)
		if err != nil {
			// One item the model could not judge is one item's failure, not the
			// edition's. This used to return, which discarded every selection
			// already made — a single malformed reply cost a whole day's digest
			// while the run's own summary still read as healthy.
			//
			// This is enrichment's posture, and deliberately so: the two passes
			// disagreeing about how much one bad reply costs is what made the
			// failure so hard to see.
			editionResult.Unjudged++
			editionReport.Absent = append(editionReport.Absent, ReportAbsence{
				Item:   candidate.Item.Filename,
				Source: candidate.Item.Source,
				Reason: ReasonSelectFailed,
				Error:  err.Error(),
			})
			r.log.Error("item selection failed; the item is unjudged and the edition continues",
				"edition", id, "item", candidate.Item.Filename, "error", err)
			continue
		}
		if selection.Selected {
			selected = append(selected, selectedItem{
				Item:       candidate.Item,
				Enrichment: candidate.Enrichment,
				Selection:  selection,
			})
			editionReport.Selected = append(editionReport.Selected, candidate.Item.Filename)
			continue
		}
		editionReport.Absent = append(editionReport.Absent, ReportAbsence{
			Item: candidate.Item.Filename, Source: candidate.Item.Source, Reason: ReasonNotSelected,
		})
	}
	editionResult.Selected = len(selected)

	// The balance pass runs here: after selection, which is the first point
	// anything holds the whole selected set, and before the title pass, so a
	// headline is never translated for an item that is about to be dropped
	// (ADR-0007 §1).
	var balanceFailed string
	if share, target := edition.Share, edition.MaxEntries; (share != nil || target != nil) && len(selected) > 0 {
		kept, dropped, usage, err := r.balance(ctx, id, selected, share, target, ledger)
		addUsage(&editionResult.Usage, usage)
		switch {
		case err != nil:
			// The cheapest correct failure is the previous behaviour. An
			// unbalanced digest is what this reader received before the ceiling
			// existed; an absent one is a regression. ADR-0007 §8.
			balanceFailed = err.Error()
			editionResult.BalanceFailed = true
			r.log.Error("the subject-share ceiling could not be applied; the digest carries every selected item and says so",
				"edition", id, "error", err)
		default:
			for _, d := range dropped {
				// Two reasons, never one. See the doctrine on ReasonDigestFull:
				// "its subject was full" and "the digest was full" look identical
				// to a reader of the digest and answer different questions about
				// the configuration.
				reason := ReasonDigestFull
				if d.LostToSubject {
					reason = ReasonSubjectShare
				}
				editionReport.Absent = append(editionReport.Absent, ReportAbsence{
					Item: d.Item.Item.Filename, Source: d.Item.Item.Source, Reason: reason,
				})
			}
			// ⚠️ The dropped items leave the report's selected list as well as
			// the digest. Left in, the report would name an item as selected
			// AND as absent, and the two lists exist precisely so a reader can
			// account for every item exactly once.
			editionReport.Selected = filenames(kept)
			editionResult.Dropped = len(dropped)
			selected = kept
			editionResult.Selected = len(selected)
		}
	}

	editionResult.Empty = len(selected) == 0
	editionReport.Empty = editionResult.Empty

	// Titles are put into the edition's language before the digest is written,
	// so the writing pass sees what the reader will see. A failure here costs
	// the language, never the digest: the items keep their source titles and the
	// edition carries on, which is the posture the select pass settled on.
	var titlesFailed string
	titleUsage, titleCounts, err := r.localiseTitles(ctx, id, edition.Language, selected, ledger)
	addUsage(&editionResult.Usage, titleUsage)
	editionReport.Titles = titleCounts
	if err != nil {
		titlesFailed = err.Error()
		editionReport.TitlesFailed = titlesFailed
		editionResult.TitlesFailed = true
		r.log.Error("titles could not be put into this edition's language; they are carried as published and the edition continues",
			"edition", id, "language", edition.Language, "error", err)
	}

	usage, err := r.writeDigest(ctx, day, digestInput{
		edition:       id,
		profile:       profile,
		language:      edition.Language,
		selected:      selected,
		sources:       r.editionSources(edition, collected),
		unjudged:      editionResult.Unjudged,
		titlesFailed:  titlesFailed,
		balanceFailed: balanceFailed,
	}, ledger)
	addUsage(&editionResult.Usage, usage)
	if err != nil {
		editionReport.Failed = err.Error()
		return editionResult, editionReport, err
	}
	return editionResult, editionReport, nil
}

// excludedBySources is the complement of admittedBySources: the enriched items
// an edition's source list kept out. An edition drawing on the whole pool
// excludes nothing.
func excludedBySources(enriched []enrichedItem, edition config.Edition) []enrichedItem {
	if edition.SelectsAll() {
		return nil
	}

	allowed := make(map[string]bool, len(edition.SourceIDs()))
	for _, id := range edition.SourceIDs() {
		allowed[id] = true
	}

	var excluded []enrichedItem
	for _, e := range enriched {
		if !allowed[e.Item.Source] {
			excluded = append(excluded, e)
		}
	}
	return excluded
}

// admittedBySources narrows the enriched pool to what an edition's source list
// allows. An edition with no list draws on the whole pool; one with an empty
// list draws on nothing, and the two are opposites rather than degrees.
func admittedBySources(enriched []enrichedItem, edition config.Edition) []enrichedItem {
	if edition.SelectsAll() {
		return enriched
	}

	allowed := make(map[string]bool, len(edition.SourceIDs()))
	for _, id := range edition.SourceIDs() {
		allowed[id] = true
	}

	admitted := make([]enrichedItem, 0, len(enriched))
	for _, e := range enriched {
		if allowed[e.Item.Source] {
			admitted = append(admitted, e)
		}
	}
	return admitted
}

// loadCollectedOutcomes reads the day's collection record, returning nil when
// there is none.
//
// Absent is not an error: a day collected by an older build has no such file,
// and an aggregation that refused to run over it would be trading a digest for
// telemetry. A digest whose Sources is empty says "not known", which is honest,
// where a fabricated all-clear would not be.
func (r *Runner) loadCollectedOutcomes(day time.Time) map[string]collect.SourceOutcome {
	raw, err := os.ReadFile(r.store.CollectedPath(day)) //nolint:gosec // path is inside the engine's own data root
	if err != nil {
		return nil
	}

	var outcomes collect.Outcomes
	if err := json.Unmarshal(raw, &outcomes); err != nil {
		r.log.Warn("collection outcomes unreadable; digests will not carry them", "error", err)
		return nil
	}
	return outcomes.Sources
}

// editionSources narrows the day's collection outcomes to the sources one
// edition actually drew on.
//
// An edition reports only its own sources on purpose. A boardgames newsletter
// naming an unrelated feed's failure would be reporting on somebody else's
// pipeline, and the reason §8 wants outcomes at all is that a NARROW edition
// cannot otherwise tell a total upstream failure from a quiet day.
func (r *Runner) editionSources(edition config.Edition, collected map[string]collect.SourceOutcome) map[string]collect.SourceOutcome {
	if len(collected) == 0 {
		return nil
	}

	if edition.SelectsAll() {
		// Every configured source, not every recorded one: a source dropped
		// from the config mid-day is no longer part of this edition's pool.
		return pickSources(collected, sortedSourceIDs(r.cfg.Sources))
	}
	return pickSources(collected, edition.SourceIDs())
}

func pickSources(collected map[string]collect.SourceOutcome, ids []string) map[string]collect.SourceOutcome {
	picked := make(map[string]collect.SourceOutcome, len(ids))
	for _, id := range ids {
		if outcome, ok := collected[id]; ok {
			picked[id] = outcome
		}
	}
	if len(picked) == 0 {
		return nil
	}
	return picked
}

func sortedSourceIDs(sources map[string]config.Source) []string {
	ids := make([]string, 0, len(sources))
	for id := range sources {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// silentSourcesNote is the markdown half of ADR-0005 §8: it names the selected
// sources that produced nothing today, so an empty digest cannot be mistaken for
// a quiet day when the real answer is that the pipeline was down.
//
// 🚨 It never carries the error text, and that is not an oversight to be tidied
// away later. This markdown is what a public newsletter delivers, and a
// newsletter must not end with a fetch exception naming an internal host or
// path. The structured half carries the error for sinks and tooling; the two
// files are split by audience, which is the older rule this follows.
func silentSourcesNote(sources map[string]collect.SourceOutcome) string {
	var silent []string
	for id, outcome := range sources {
		if outcome.Items == 0 {
			silent = append(silent, id)
		}
	}
	if len(silent) == 0 {
		return ""
	}
	sort.Strings(silent)

	noun := "source"
	if len(silent) > 1 {
		noun = "sources"
	}
	return fmt.Sprintf("\nNo items were collected today from %d selected %s: %s.\n",
		len(silent), noun, strings.Join(silent, ", "))
}

// unjudgedNote tells the reader that part of the day was never asked about.
//
// 🚨 It exists because of what an empty digest means without it. "Nothing
// cleared the bar" and "nothing was asked" produce the same page and are
// opposite facts, and the reader is the one person who cannot check which
// happened. It is written on non-empty digests too: a digest missing a quarter
// of its candidates is incomplete in a way its own contents cannot show.
//
// It carries the count and never the error, following silentSourcesNote for the
// same reason — this markdown is what a sink delivers, and a delivered document
// must not end in an exception.
func unjudgedNote(unjudged int) string {
	if unjudged <= 0 {
		return ""
	}

	noun := "item"
	if unjudged > 1 {
		noun = "items"
	}
	return fmt.Sprintf("\n%d %s could not be assessed today and are not represented above.\n",
		unjudged, noun)
}

// untranslatedTitlesNote tells the reader that the headlines below are in
// whatever language they were published in, rather than in theirs.
//
// Without it the failure is invisible in exactly the case it matters: a reader
// who sees a headline in another language has no way to tell "this publisher
// writes in that language and we could not change it" from "everything is
// working and this is simply how it was published". The two render identically.
//
// It carries the outcome and never the error, following unjudgedNote and
// silentSourcesNote — the error text is on the digest's structured half, where
// tooling reads it (ADR-0005 §8).
func untranslatedTitlesNote(titlesFailed, language string) string {
	if titlesFailed == "" || language == "" {
		return ""
	}
	return fmt.Sprintf("\nHeadlines could not be put into %s today and are shown as they were published.\n", language)
}

// unbalancedNote tells the reader that no subject was held to its share today.
//
// Without it the failure is invisible in exactly the case it matters: a digest
// dominated by one subject reads the same whether the ceiling looked and found
// nothing to trim or never ran at all. The second is the reader's own
// instruction going unenforced, and it is the one they would want to know
// about.
//
// It carries the outcome and never the error, following unjudgedNote,
// silentSourcesNote and untranslatedTitlesNote — the error text is on the
// digest's structured half, where tooling reads it (ADR-0005 §8).
func unbalancedNote(balanceFailed string) string {
	if balanceFailed == "" {
		return ""
	}
	return "\nToday's items could not be sorted by subject, so no subject was held to its usual share of this digest.\n"
}

// sortedEditionIDs gives editions a stable order, so two runs over the same day
// write the same things in the same sequence and a log is comparable.
func sortedEditionIDs(editions map[string]config.Edition) []string {
	ids := make([]string, 0, len(editions))
	for id := range editions {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func addUsage(total *llm.Usage, add llm.Usage) {
	total.PromptTokens += add.PromptTokens
	total.CompletionTokens += add.CompletionTokens
	total.TotalTokens += add.TotalTokens
}

// readProfile reads a reader-owned relevance profile verbatim. The engine never
// infers, rewrites or caches an interpretation of one: it is the input the
// reader fully controls (ADR-0001).
func readProfile(path string) (string, error) {
	raw, err := os.ReadFile(path) //nolint:gosec // path comes from the operator's own config
	if err != nil {
		return "", fmt.Errorf("read relevance profile %s: %w", path, err)
	}
	if strings.TrimSpace(string(raw)) == "" {
		// An empty profile matches nothing, so every item would be passed over
		// and the edition's digest would always be empty — a silent, confusing
		// no-op. Say so.
		return "", fmt.Errorf("relevance profile %s is empty: it is what this edition selects against, so nothing would ever be selected", path)
	}
	return string(raw), nil
}

// enrichOutcome carries a neutral reading with the accounting for the call that
// produced it, so a reused enrichment can be told apart from a paid-for one.
type enrichOutcome struct {
	enrichment Enrichment
	usage      llm.Usage
}

// enrich returns one item's neutral reading, reusing a recorded one when the
// item has already been enriched. The second result reports whether it came
// from state.
//
// The cache key is the item filename alone, which is only correct because the
// result carries no audience: the same reading serves every edition. What it is
// NOT keyed on is what produced it, so the model and prompt version are checked
// before a record is trusted — a changed prompt would otherwise be served stale
// results indefinitely, with nothing in the config looking different.
func (r *Runner) enrich(ctx context.Context, item store.StoredItem, state State, ledger *spendLedger) (enrichOutcome, bool, error) {
	if prior, ok := state.Items[item.Filename]; ok && prior.Enrichment != nil &&
		prior.Status != StatusFailed &&
		prior.Model == r.cfg.Aggregator.Models.Item &&
		prior.PromptVersion == enrichPromptVersion {
		return enrichOutcome{enrichment: *prior.Enrichment, usage: prior.Usage}, true, nil
	}

	started := r.now()
	resp, err := r.client.Complete(ctx, llm.Request{
		Model:    r.cfg.Aggregator.Models.Item,
		Messages: buildEnrichMessages(item),
	})
	// Recorded before the parse check: the call was made and billed whether or
	// not its answer turned out to be usable, and a report that hid the spend
	// on failed calls would understate a day of malformed replies.
	if err == nil {
		ledger.record(PassEnrich, r.cfg.Aggregator.Models.Item,
			resp.Usage.PromptTokens, resp.Usage.CompletionTokens, r.now().Sub(started))
	}
	if err != nil {
		return enrichOutcome{}, false, err
	}

	enrichment, err := parseEnrichment(resp.Content)
	if err != nil {
		return enrichOutcome{}, false, err
	}
	return enrichOutcome{enrichment: enrichment, usage: resp.Usage}, false, nil
}

// selectItem asks one edition whether it wants an enriched item. It is given
// the neutral summary and data points rather than the full item, which is what
// makes a selection pass cheaper than the judgement it replaces.
// A malformed reply is retried once. A truncated response is a property of that
// one generation rather than of the item, so asking again is worth one call —
// but only once, because the failure is input-dependent: the reply that broke
// this pass was the model quoting a long profile back at itself, and an item
// and profile that produce an over-long reason will tend to produce it again.
// Retrying harder would multiply the spend on exactly the items least likely to
// come back clean.
//
// Only the parse is retried. A transport error is the client's to answer for,
// and re-sending on top of whatever it is already doing is not this pass's call
// to make.
//
// 🚨 The retry earns its call only while the endpoint's sampling is
// non-deterministic, and nothing in this repo states that it is: llm.Request
// sends Temperature only when set, and this pass does not set it, so the
// default belongs to the endpoint. Pinning a deterministic temperature for
// selection is a reasonable change on its own terms, and it would silently
// turn this retry into a byte-identical re-send — doubling spend on exactly
// the items least able to benefit. The two decisions have to be made together.
const selectParseAttempts = 2

func (r *Runner) selectItem(ctx context.Context, profile string, candidate enrichedItem, ledger *spendLedger) (Selection, llm.Usage, error) {
	var usage llm.Usage
	var lastErr error

	for attempt := 1; attempt <= selectParseAttempts; attempt++ {
		started := r.now()
		resp, err := r.client.Complete(ctx, llm.Request{
			Model:    r.cfg.Aggregator.Models.Item,
			Messages: buildSelectMessages(profile, candidate),
		})
		if err == nil {
			ledger.record(PassSelect, r.cfg.Aggregator.Models.Item,
				resp.Usage.PromptTokens, resp.Usage.CompletionTokens, r.now().Sub(started))
		}
		if err != nil {
			return Selection{}, usage, err
		}

		// Every attempt was billed, so every attempt is added. Returning only
		// the successful call's usage would under-report a day of retries and
		// make the retry look free.
		addUsage(&usage, resp.Usage)

		selection, parseErr := parseSelection(resp.Content)
		if parseErr == nil {
			return selection, usage, nil
		}
		lastErr = parseErr
		if attempt < selectParseAttempts {
			r.log.Warn("select reply was not usable JSON; asking once more",
				"item", candidate.Item.Filename, "error", parseErr)
		}
	}

	return Selection{}, usage, lastErr
}

// digestInput is everything one edition's digest is written from. It is a struct
// because the alternative is a ninth positional string argument, and the last
// two additions to this call were both a language and an error message — two
// strings whose order nothing but their names distinguishes.
type digestInput struct {
	edition  string
	profile  string
	language string
	selected []selectedItem
	sources  map[string]collect.SourceOutcome
	unjudged int

	// titlesFailed is why the title pass did not run to completion, empty when
	// it succeeded or was never needed.
	titlesFailed string

	// balanceFailed is why the subject-share ceiling could not be applied, empty
	// when it ran or when the edition configures no share.
	balanceFailed string
}

// groupParseAttempts mirrors titleParseAttempts and selectParseAttempts: one
// retry on a reply that did not parse, none on a transport error, and every
// attempt billed.
//
// A retry is worth having here because the reply is checked hard — a partition
// missing one index of thirty is rejected outright — so the most likely failure
// is a near-miss the same request would not repeat, rather than a request the
// model cannot answer.
const groupParseAttempts = 2

// balance groups an edition's selected items by subject and trims each subject
// to its share, returning what survives and what it removed.
//
// The split between the two halves is ADR-0007 §2: the grouping is a judgement
// and needs a model, the ceiling is arithmetic and must not. Everything after
// the reply is parsed is deterministic and testable without a model.
func (r *Runner) balance(ctx context.Context, edition string, selected []selectedItem, share *float64, target *int, ledger *spendLedger) ([]selectedItem, []droppedItem, llm.Usage, error) {
	groups, usage, err := r.groupBySubject(ctx, edition, selected, ledger)
	if err != nil {
		return nil, nil, usage, err
	}
	kept, dropped := fillDigest(selected, groups, share, target)
	return kept, dropped, usage, nil
}

// groupBySubject asks for one partition of the selected set.
//
// It uses the item model rather than the digest model, following the title
// pass: both are whole-set auxiliary calls that classify rather than write, and
// the writing model is reserved for the pass that produces prose.
func (r *Runner) groupBySubject(ctx context.Context, edition string, selected []selectedItem, ledger *spendLedger) ([]subjectGroup, llm.Usage, error) {
	var usage llm.Usage
	var lastErr error

	for attempt := 1; attempt <= groupParseAttempts; attempt++ {
		started := r.now()
		resp, err := r.client.Complete(ctx, llm.Request{
			Model:    r.cfg.Aggregator.Models.Item,
			Messages: buildGroupMessages(selected),
		})
		if err != nil {
			return nil, usage, err
		}
		ledger.record(PassGroup, r.cfg.Aggregator.Models.Item,
			resp.Usage.PromptTokens, resp.Usage.CompletionTokens, r.now().Sub(started))

		// Every attempt was billed, so every attempt is added.
		addUsage(&usage, resp.Usage)

		groups, parseErr := parseGrouping(resp.Content, len(selected))
		if parseErr == nil {
			return groups, usage, nil
		}
		lastErr = parseErr
		if attempt < groupParseAttempts {
			r.log.Warn("the subject grouping was not usable; asking once more",
				"edition", edition, "error", parseErr)
		}
	}

	return nil, usage, lastErr
}

// filenames names a set of selected items, for the report's selected list.
func filenames(selected []selectedItem) []string {
	out := make([]string, 0, len(selected))
	for _, s := range selected {
		out = append(out, s.Item.Filename)
	}
	return out
}

// titleParseAttempts mirrors selectParseAttempts, for the reasons recorded
// there: one retry on a reply that did not parse, none on a transport error,
// and every attempt billed.
const titleParseAttempts = 2

// localiseTitles fills in each selected item's headline in the edition's
// language, and does nothing at all when the edition names no language.
//
// It is ONE call for the whole edition rather than one per headline. The unit
// that needs translating is the day's selection, not the item: a per-item call
// would multiply the cost of a language by the size of the digest, and it would
// re-ask on every re-run for items whose headline never changed. It runs after
// selection so it only ever pays for headlines that reached the reader — the
// items an edition passed over are the majority, and none of them is worth a
// token.
//
// A headline already in the reader's language costs nothing: the pass is told to
// omit those, so they consume no output tokens and produce no entry to apply.
//
// 🚨 The caller must treat an error as the loss of a language and not the loss
// of an edition. Every item keeps Item.Title, which is a correct headline in the
// wrong language — strictly better than no digest.
//
// The returned counts are nil exactly when the pass was not attempted, and are
// carried into the report so a pass that changed nothing can be told apart from
// one that did nothing. They are returned even when the pass fails, because it
// was attempted — the counts say what it was asked to do, and the caller records
// the cause beside them (TitleCounts).
func (r *Runner) localiseTitles(ctx context.Context, edition, language string, selected []selectedItem, ledger *spendLedger) (llm.Usage, *TitleCounts, error) {
	var usage llm.Usage
	if language == "" || len(selected) == 0 {
		return usage, nil, nil
	}

	asked := map[int]bool{}
	titles := make([]numberedTitle, 0, len(selected))
	for i, s := range selected {
		title := strings.TrimSpace(s.Item.Title)
		if title == "" {
			continue
		}
		titles = append(titles, numberedTitle{index: i, title: title})
		asked[i] = true
	}
	if len(titles) == 0 {
		return usage, nil, nil
	}
	counts := &TitleCounts{Offered: len(titles)}

	var lastErr error
	for attempt := 1; attempt <= titleParseAttempts; attempt++ {
		started := r.now()
		resp, err := r.client.Complete(ctx, llm.Request{
			Model:    r.cfg.Aggregator.Models.Item,
			Messages: buildTitleMessages(language, titles),
		})
		if err == nil {
			ledger.record(PassTitle, r.cfg.Aggregator.Models.Item,
				resp.Usage.PromptTokens, resp.Usage.CompletionTokens, r.now().Sub(started))
		}
		if err != nil {
			return usage, counts, err
		}

		// Every attempt was billed, so every attempt is added.
		addUsage(&usage, resp.Usage)

		translated, parseErr := parseTitles(resp.Content, asked)
		if parseErr == nil {
			counts.Returned = len(translated)
			for i, title := range translated {
				// A headline that came back identical is one that needed nothing,
				// whatever the pass thought it was doing. Recording it would put
				// the same string in the payload twice and make a consumer render
				// an "original" alongside itself.
				if title == strings.TrimSpace(selected[i].Item.Title) {
					continue
				}
				selected[i].TitleTranslated = title
				counts.Changed++
			}
			r.log.Info("title pass finished",
				"edition", edition, "language", language,
				"offered", counts.Offered, "returned", counts.Returned, "changed", counts.Changed)
			return usage, counts, nil
		}
		lastErr = parseErr
		if attempt < titleParseAttempts {
			r.log.Warn("title reply was not usable; asking once more",
				"edition", edition, "error", parseErr)
		}
	}

	return usage, counts, lastErr
}

// writeDigest renders and writes both digest files, returning the markdown.
//
// A day with nothing relevant skips the model entirely: there is nothing to
// write a digest from, the correct output is the empty marker, and asking a
// model to write about nothing is exactly how filler gets produced.
func (r *Runner) writeDigest(ctx context.Context, day time.Time, in digestInput, ledger *spendLedger) (llm.Usage, error) {
	var markdown string
	var usage llm.Usage

	if len(in.selected) == 0 {
		markdown = fmt.Sprintf("# Digest — %s\n\n%s%s%s\n",
			store.Day(day), emptyDigestMarker, unjudgedNote(in.unjudged), silentSourcesNote(in.sources))
	} else {
		started := r.now()
		resp, err := r.client.Complete(ctx, llm.Request{
			Model:    r.cfg.Aggregator.Models.Digest,
			Messages: buildDigestMessages(in.profile, in.language, in.selected),
		})
		if err == nil {
			ledger.record(PassDigest, r.cfg.Aggregator.Models.Digest,
				resp.Usage.PromptTokens, resp.Usage.CompletionTokens, r.now().Sub(started))
		}
		if err != nil {
			return usage, fmt.Errorf("digest pass: %w", err)
		}
		usage = resp.Usage
		body := strings.TrimSpace(resp.Content)
		if body == "" {
			return usage, errors.New("digest pass returned no text")
		}
		markdown = fmt.Sprintf("# Digest — %s\n\n%s%s%s%s\n",
			store.Day(day), body, unjudgedNote(in.unjudged),
			untranslatedTitlesNote(in.titlesFailed, in.language), unbalancedNote(in.balanceFailed))
	}

	digest := Digest{
		Schema:        DigestSchema,
		Day:           store.Day(day),
		Edition:       in.edition,
		GeneratedAt:   r.now().UTC().Format(time.RFC3339),
		Empty:         len(in.selected) == 0,
		Unjudged:      in.unjudged,
		TitlesFailed:  in.titlesFailed,
		BalanceFailed: in.balanceFailed,
		Sources:       in.sources,
		Items:         make([]DigestItem, 0, len(in.selected)),
	}
	for _, s := range in.selected {
		digest.Items = append(digest.Items, DigestItem{
			Source:          s.Item.Source,
			URL:             s.Item.URL,
			Title:           s.Item.Title,
			TitleTranslated: s.TitleTranslated,
			Summary:         s.Enrichment.Summary,
			Score:           s.Selection.Score,
			Reason:          s.Selection.Reason,
			Points:          s.Enrichment.Points,
			Tags:            s.Enrichment.Tags,
			Category:        s.Enrichment.Category,
		})
	}

	structured, err := json.MarshalIndent(digest, "", "  ")
	if err != nil {
		return usage, fmt.Errorf("encode digest: %w", err)
	}

	mdPath, jsonPath := r.store.DigestPaths(day, in.edition)
	if err := r.store.WriteAtomic(mdPath, []byte(markdown)); err != nil {
		return usage, fmt.Errorf("write digest markdown: %w", err)
	}
	if err := r.store.WriteAtomic(jsonPath, append(structured, '\n')); err != nil {
		return usage, fmt.Errorf("write digest json: %w", err)
	}
	return usage, nil
}

func (r *Runner) loadState(day time.Time) State {
	state := State{Schema: stateSchema, Day: store.Day(day), Items: map[string]ItemState{}}

	raw, err := os.ReadFile(r.store.StatePath(day)) //nolint:gosec // path is inside the engine's own data root
	if err != nil {
		return state
	}
	var loaded State
	if err := json.Unmarshal(raw, &loaded); err != nil {
		// A corrupt state file costs a re-run, not the pass. Say so and start
		// clean rather than failing on bookkeeping.
		r.log.Warn("state file unreadable, starting the day fresh", "error", err)
		return state
	}
	if loaded.Schema != stateSchema {
		// Relabelling another version's data as current is worse than losing
		// it: the fields may mean something different, and the cost of starting
		// fresh is one day's re-run rather than a digest built on
		// misinterpreted bookkeeping.
		r.log.Warn("state file was written by a different schema, starting the day fresh",
			"found", loaded.Schema, "want", stateSchema)
		return state
	}
	if loaded.Items == nil {
		loaded.Items = map[string]ItemState{}
	}
	loaded.Day = state.Day
	return loaded
}

func (r *Runner) saveState(day time.Time, state State) {
	state.UpdatedAt = r.now().UTC().Format(time.RFC3339)

	raw, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		r.log.Error("could not encode state", "error", err)
		return
	}
	if err := r.store.WriteAtomic(r.store.StatePath(day), append(raw, '\n')); err != nil {
		// Bookkeeping failing does not invalidate a written digest, so this is
		// reported rather than raised: the cost is a re-run paying twice.
		r.log.Error("could not write state", "error", err)
	}
}

// unfence strips a fenced code block wrapper.
//
// Models routinely wrap JSON in one despite being asked not to, so it is
// removed before decoding rather than treated as a failure — the alternative is
// discarding a correct answer over its packaging.
//
// The opening and closing fences are removed independently: a reply that opens
// a fence and never closes it is still a JSON answer. If it was cut short
// instead, the decoder now reports the missing end of the JSON rather than the
// fence in front of it.
func unfence(content string) string {
	text := strings.TrimSpace(content)
	if !strings.HasPrefix(text, "```") {
		return text
	}

	inner := text[3:]
	// A payload that is already complete JSON after the opening tag is kept
	// whole: a literal triple backtick inside one of its strings is not a
	// closing fence.
	if whole := stripFenceTag(inner); json.Valid([]byte(whole)) {
		return whole
	}
	if end := strings.LastIndex(inner, "```"); end >= 0 {
		inner = inner[:end]
	}
	return stripFenceTag(inner)
}

// stripFenceTag removes the language tag after an opening fence and trims the
// result. The tag runs from the fence to the first whitespace, or to the
// payload when minified JSON follows it directly. Anything that is not a tag
// word is already the payload, so it is kept.
func stripFenceTag(inner string) string {
	switch i := strings.IndexFunc(inner, unicode.IsSpace); {
	case i >= 0 && isFenceTag(inner[:i]):
		inner = inner[i:]
	case i < 0 && isFenceTag(inner):
		inner = "" // a fence and a tag with nothing after them
	default:
		if j := strings.IndexAny(inner, "{["); j > 0 && isFenceTag(inner[:j]) {
			inner = inner[j:]
		}
	}
	return strings.TrimSpace(inner)
}

// isFenceTag reports whether s can be a code fence's language tag, such as
// "json". The empty tag counts: a fence followed directly by a newline.
func isFenceTag(s string) bool {
	for _, r := range s {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && !strings.ContainsRune("+-_.", r) {
			return false
		}
	}
	return true
}

// parseEnrichment decodes the enrichment pass's reply.
func parseEnrichment(content string) (Enrichment, error) {
	text := unfence(content)

	var e Enrichment
	if err := json.Unmarshal([]byte(text), &e); err != nil {
		return Enrichment{}, fmt.Errorf("enrich pass did not return usable JSON: %w (got: %s)", err, snippet(text))
	}
	if strings.TrimSpace(e.Summary) == "" {
		// The summary is what every selection pass reads instead of the item.
		// Without it an edition would be judging blank text and would suppress
		// everything, which looks exactly like a quiet day.
		return Enrichment{}, errors.New("enrich pass returned no summary: it is what every edition reads in place of the item")
	}
	if e.Salience < 0 || e.Salience > 1 {
		// Out of range means the model was not working on the scale the floor
		// and the report are stated in, so the number is not comparable to
		// anything. Rejecting is better than clamping, which would invent a
		// value and hide that the scale was misunderstood.
		return Enrichment{}, fmt.Errorf("enrich pass returned salience %v, outside the 0.0-1.0 scale", e.Salience)
	}
	return e, nil
}

// parseSelection decodes one edition's verdict on one item.
func parseSelection(content string) (Selection, error) {
	text := unfence(content)

	var s Selection
	if err := json.Unmarshal([]byte(text), &s); err != nil {
		return Selection{}, fmt.Errorf("select pass did not return usable JSON: %w (got: %s)", err, snippet(text))
	}
	return s, nil
}

// parseTitles decodes the title pass's reply into item index → headline, given
// the set of indexes the pass was actually asked about.
//
// 🚨 An index outside that set fails the whole reply rather than being skipped.
// A reply that answers about a headline it was not given is not a reply with one
// bad entry in it — it is a reply that is not aligned with the request, and the
// entries that DO land on real items are then the dangerous ones: they attach
// one item's headline to another item and look entirely correct doing it. There
// is no way to tell a shifted mapping from a correct one entry by entry, so the
// only safe reading of a misalignment is that none of it can be trusted.
func parseTitles(content string, asked map[int]bool) (map[int]string, error) {
	text := unfence(content)

	var reply struct {
		Titles []struct {
			Index int    `json:"index"`
			Title string `json:"title"`
		} `json:"titles"`
	}
	if err := json.Unmarshal([]byte(text), &reply); err != nil {
		return nil, fmt.Errorf("title pass did not return usable JSON: %w (got: %s)", err, snippet(text))
	}

	out := make(map[int]string, len(reply.Titles))
	for _, t := range reply.Titles {
		if !asked[t.Index] {
			return nil, fmt.Errorf("title pass answered about headline %d, which it was not given: the reply is not aligned with the request", t.Index)
		}
		if _, seen := out[t.Index]; seen {
			return nil, fmt.Errorf("title pass answered twice about headline %d", t.Index)
		}
		title := strings.TrimSpace(t.Title)
		if title == "" {
			// Omitting a headline and returning it empty are the same statement —
			// nothing to change here — and neither is a failure.
			continue
		}
		out[t.Index] = title
	}
	return out, nil
}

func snippet(s string) string {
	const limit = 200
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > limit {
		return s[:limit] + "…"
	}
	return s
}
