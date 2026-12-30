package database

import (
	"cmp"
	"emcsrw/internal/store"
	"emcsrw/pkg/api/oapi"
	"emcsrw/pkg/utils/sets"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/samber/lo/parallel"
)

// Since `Worth` is usually a massive number, we consider it only slightly by scaling
// it down by a negative multiplier, while raising the ones that matter.
var DEFAULT_ALLIANCE_WEIGHTS = AllianceWeights{
	Residents: 20,   // Baseline
	Nations:   16,   // 20% less important than Residents
	Towns:     12,   // 40% less important than Residents
	LandValue: 0.02, // Land value of all towns in this alliance. Initial cost + town blocks.
}

type NationEntry struct {
	Nation oapi.NationInfo
	Puppet bool
}

// UUID -> AllianceRankInfo
type RankedAlliances = map[uint64]AllianceRankInfo
type AllianceRankInfo struct {
	UUID  uint64
	Rank  int
	Score float64
	Stats AllianceStats
}

type AllianceWeights AllianceStats
type AllianceStats struct {
	Residents, Nations, Towns, LandValue float64
}

type AllianceColours struct {
	Fill    *string `json:"fill"` // TODO: Should this even be pointer? Either no colour, fill, or both. Not outline only.
	Outline *string `json:"outline"`
}

type AllianceOptionals struct {
	Leaders     sets.Set[string] `json:"leaders,omitempty"`     // All UUIDs of alliance leaders that exist on EMC.
	ImageURL    *string          `json:"imageURL,omitempty"`    // The URL of the flag/image representing this alliance.
	DiscordCode *string          `json:"discordCode,omitempty"` // The code within the invite link to the alliance's discord server.
	Colours     *AllianceColours `json:"colours,omitempty"`     // The alliance's fill/outline colours (used in the Dynmap+ extension).
	NationHQ    *string          `json:"nationHQ,omitempty"`    // The UUID of the alliance's main nation - its "headquarters".
}

type AllianceType string

const (
	AllianceTypeMeganation   AllianceType = "mega"
	AllianceTypeOrganisation AllianceType = "org"
	AllianceTypePact         AllianceType = "pact"
)

// func NewAllianceType(s string) AllianceType {
// 	s = strings.TrimSpace(strings.ToLower(s))

// 	switch s {
// 	case "mega", "meganation":
// 		return AllianceTypeMeganation
// 	case "org", "organisation", "organization":
// 		return AllianceTypeOrganisation
// 	default:
// 		return AllianceTypePact
// 	}
// }

// The colloquial, long name of the alliance type. Eg: "mega" becomes "Meganation".
func (t AllianceType) Colloquial() string {
	switch t {
	case AllianceTypeMeganation:
		return "Meganation"
	case AllianceTypeOrganisation:
		return "Organisation"
	default:
		return "Pact"
	}
}

func (t AllianceType) Valid() bool {
	switch t {
	case AllianceTypeMeganation, AllianceTypeOrganisation, AllianceTypePact:
		return true
	default:
		return false
	}
}

// Make sure when an alliance is marshalled (like when saving to a file) that the type defaults to pact.
// This way, we avoid the issue where the type can be its zero-value (empty string) when querying.
func (t AllianceType) MarshalJSON() ([]byte, error) {
	if t == "" {
		t = AllianceTypePact
	}

	return json.Marshal(string(t))
}

// TODO: Change 'Parent' to a UUID or Name/UUID pair since using an identifier could
// break the link if the alliance changes its identifier after this was already set.
type Alliance struct {
	UUID                         uint64            `json:"uuid"`              // First 48bits = ms timestamp. Extra 16bits = randomness.
	Identifier                   string            `json:"identifier"`        // Case-insensitive colloquial short name for lookup.
	Label                        string            `json:"label"`             // Full name for display purposes.
	RepresentativeID             *string           `json:"representativeID"`  // Discord ID of the user representing this alliance.
	Parent                       *string           `json:"parent"`            // The Identifier (not UUID) of the parent alliance this alliance is a child of.
	OwnNations                   sets.Set[string]  `json:"ownNations"`        // UUIDs of nations in THIS alliance only.
	UpdatedTimestamp             *uint64           `json:"updatedTimestamp"`  // Unix timestamp (ms) at which the last update was made to this alliance.
	MaintenanceReminderTimestamp *uint64           `json:"reminderTimestamp"` // Unix timestamp (ms) at which the last maintenance reminder was sent.
	Optional                     AllianceOptionals `json:"optional"`          // Extra properties that are not required for basic alliance functionality.
	Type                         AllianceType      `json:"type"`              // Type of alliance. See AllianceType consts.
}

// Deletes the input alliances from the store and writes the changes to the database immediately
// to make sure the changes stick without waiting for graceful shutdown (since the bot
// could panic and not recover at any moment and the disband changes would be lost).
func DisbandAlliances(allianceStore *store.Store[Alliance], alliances ...Alliance) error {
	for _, a := range alliances {
		allianceStore.Delete(strings.ToLower(a.Identifier))
	}

	return allianceStore.WriteSnapshot()
}

func (a Alliance) IsInactive(threshold time.Time) bool {
	if a.UpdatedTimestamp == nil {
		return false // The alliance is likely broken as this should always be set at some point (but it isn't inactive per-se).
	}

	// Consider an alliance inactive if it hasn't been updated since the threshold.
	inactiveThreshold := uint64(threshold.UnixMilli())
	return *a.UpdatedTimestamp < inactiveThreshold
}

// Deletes the input alliances from the store and writes the changes to the database immediately
// to make sure the changes stick without waiting for graceful shutdown (since the bot
// could panic and not recover at any moment and the disband changes would be lost).
func DisbandAlliances(allianceStore *store.Store[Alliance], alliances ...Alliance) (err error) {
	for _, a := range alliances {
		allianceStore.Delete(strings.ToLower(a.Identifier))
	}

	return allianceStore.WriteSnapshot()
}

func (a Alliance) IsInactive() bool {
	if a.UpdatedTimestamp == nil {
		return false // The alliance is likely broken as this should always be set at some point (but it isn't inactive per-se).
	}

	// Consider an alliance inactive if it hasn't been updated in the last 30 days.
	time30d := time.Now().Add(-30 * 24 * time.Hour)
	inactiveThreshold := uint64(time30d.UnixMilli())
	return *a.UpdatedTimestamp < inactiveThreshold
}

func (a Alliance) CreatedTimestamp() uint64 {
	return a.UUID >> 16
}

func (a *Alliance) MarkUpdated() {
	now := uint64(time.Now().UnixMilli())
	a.UpdatedTimestamp = &now
}

func (a *Alliance) MarkReminderSent() {
	now := uint64(time.Now().UnixMilli())
	a.MaintenanceReminderTimestamp = &now
}

func (a Alliance) HasReminderSince(inactiveThreshold time.Time) bool {
	if a.MaintenanceReminderTimestamp == nil {
		return false
	}

	thresholdUnix := uint64(inactiveThreshold.UnixMilli())
	return *a.MaintenanceReminderTimestamp >= thresholdUnix
}

// TODO: Precompute a parent → children map once when loading/updating alliances.
func (a *Alliance) ChildAlliances(alliances []Alliance) (children ChildAlliances) {
	for _, cur := range alliances {
		if cur.Identifier == a.Identifier || cur.Parent == nil {
			continue // skip self and alliances without parent
		}
		if *cur.Parent == a.Identifier {
			children = append(children, cur)
		}
	}

	return
}

func (a *Alliance) QueryAllNations(alliances []Alliance, nationStore *store.Store[oapi.NationInfo]) []NationEntry {
	childAlliances := a.ChildAlliances(alliances)
	childNations := nationStore.GetFromSet(childAlliances.NationIds())
	ownNations := nationStore.GetFromSet(a.OwnNations)

	merged := make([]NationEntry, 0, len(ownNations)+len(childNations))
	for _, n := range ownNations {
		merged = append(merged, NationEntry{Nation: n, Puppet: false})
	}
	for _, n := range childNations {
		merged = append(merged, NationEntry{Nation: n, Puppet: true})
	}

	return merged
}

// Attempts to set the alliance leaders given their IGNs.
//
// The leaders are stored in UUID form if they exist, otherwise the IGN will be added to the `invalid` output slice.
func (a *Alliance) SetLeaders(playerStore *store.Store[BasicPlayer], igns ...string) (invalid []string, err error) {
	playerByName := playerStore.EntriesFunc(func(p BasicPlayer) string {
		return strings.ToLower(p.Name)
	})

	// Report names of any leader igns that weren't valid (not found in the player store).
	leaderSet := sets.New[string]()
	for _, ign := range igns {
		p, ok := playerByName[strings.ToLower(ign)]
		if !ok {
			invalid = append(invalid, ign)
			continue
		}

		leaderSet.Add(p.UUID)
	}

	a.Optional.Leaders = leaderSet
	return
}

// Returns a map of leaders where key is the leader's UUID and value is their OAPI player data.
// func (a Alliance) QueryLeaders() (map[string]oapi.PlayerInfo, error) {
// 	if len(a.Optional.Leaders) < 1 {
// 		return nil, fmt.Errorf("no leaders exist to query")
// 	}

// 	// I doubt we'll ever have an alliance with more leaders than the player query limit,
// 	// so there shouldn't be a need to send more than one request.
// 	leaders, err := oapi.QueryPlayers(a.Optional.Leaders...)
// 	if err != nil {
// 		return nil, fmt.Errorf("error occurred:\n%v", err)
// 	}

// 	return lo.SliceToMap(leaders, func(p oapi.PlayerInfo) (string, oapi.PlayerInfo) {
// 		return p.UUID, p
// 	}), nil
// }

// Returns a map of leaders where key is the leader's UUID and value is their basic player data.
func (a Alliance) Leaders(playerStore *store.Store[BasicPlayer]) ([]BasicPlayer, error) {
	leaderCount := len(a.Optional.Leaders)
	if leaderCount < 1 {
		return nil, fmt.Errorf("cannot query leaders. none set")
	}

	players := playerStore.GetFromSet(a.Optional.Leaders)
	if len(players) < 1 {
		return nil, fmt.Errorf("leader(s) are set but do not exist")
	}

	return players, nil
}

// TODO: Maybe just use player store for only one argument and existence check
func (a Alliance) LeaderNames(reslist, townlesslist *oapi.EntityList) (names []string) {
	for id := range a.Optional.Leaders {
		if name, ok := (*reslist)[id]; ok {
			names = append(names, name)
			continue
		}
		if name, ok := (*townlesslist)[id]; ok {
			names = append(names, name)
		}
	}

	return
}

func (a Alliance) Stats(ownNations []oapi.NationInfo, puppetNations []oapi.NationInfo) (
	towns []oapi.Entity,
	residents, area, landValue int,
) {
	nations := append(ownNations, puppetNations...)

	mu := sync.Mutex{}
	parallel.ForEach(nations, func(n oapi.NationInfo, _ int) {
		r := n.Stats.NumResidents
		ar := n.Stats.NumTownBlocks
		ts := n.Towns

		mu.Lock()
		residents += r
		area += ar
		towns = append(towns, ts...)
		mu.Unlock()
	})

	townsCount := len(towns)

	townsChunkWorth := (area - townsCount) * 16 // Every chunk after the first free one.
	townsBaseWorth := townsCount * 64           // Actual cost of town creation.
	landValue = townsChunkWorth + townsBaseWorth

	return
}

func GetRankedAlliances(
	allianceStore *store.Store[Alliance],
	nationStore *store.Store[oapi.NationInfo],
	w AllianceWeights,
) (alliancesRankInfo map[uint64]AllianceRankInfo, alliances []Alliance) {
	alliances = allianceStore.Values()
	allianceCount := len(alliances)

	stats := make([]AllianceStats, allianceCount)
	for i, a := range alliances {
		// collect own nations
		ownNations := nationStore.GetFromSet(a.OwnNations)

		puppetNationIDs := a.ChildAlliances(alliances).NationIds()
		puppetNations := nationStore.GetFromSet(puppetNationIDs)

		towns, residents, _, landVal := a.Stats(ownNations, puppetNations)
		s := AllianceStats{
			Residents: float64(residents),
			Nations:   float64(len(ownNations) + len(puppetNations)),
			Towns:     float64(len(towns)),
			LandValue: float64(landVal),
		}

		stats[i] = s
	}

	ranked := make([]AllianceRankInfo, allianceCount)
	for i, a := range alliances {
		s := stats[i]

		// Scores could be in the millions, scale down to ensure its readable.
		score := s.Residents*w.Residents + s.Towns*w.Towns + s.Nations*w.Nations + s.LandValue*w.LandValue
		ranked[i] = AllianceRankInfo{
			UUID:  a.UUID,
			Score: score,
			Stats: s,
		}
	}

	// sort by score and assign rank based on new index
	slices.SortFunc(ranked, func(a, b AllianceRankInfo) int {
		return cmp.Compare(b.Score, a.Score)
	})
	for i := range ranked {
		ranked[i].Rank = i + 1 // start from 1, where 1 is the best rank.
	}

	alliancesRankInfo = make(map[uint64]AllianceRankInfo, allianceCount)
	for _, info := range ranked {
		alliancesRankInfo[info.UUID] = info
	}

	return
}

type ChildAlliances []Alliance

func (a ChildAlliances) NationIds() sets.Set[string] {
	s := sets.New[string]()
	for _, child := range a {
		for uuid := range child.OwnNations {
			s.Add(uuid)
		}
	}

	return s
}

func GetRankInfo(
	alliance *Alliance, mdb *Database,
) (*AllianceRankInfo, error) {
	allianceStore, errA := GetStore(mdb, ALLIANCES_STORE)
	nationStore, errN := GetStore(mdb, NATIONS_STORE)

	var rankInfo *AllianceRankInfo
	if errA == nil && errN == nil {
		alliancesRankInfo, _ := GetRankedAlliances(
			allianceStore,
			nationStore,
			DEFAULT_ALLIANCE_WEIGHTS,
		)

		if info, ok := alliancesRankInfo[alliance.UUID]; ok {
			rankInfo = &info
		}
	} else {
		return nil, fmt.Errorf(
			"Could not get alliance rank of %s because alliance or nation store was not available", alliance.Identifier,
		)
	}

	return rankInfo, nil
}
