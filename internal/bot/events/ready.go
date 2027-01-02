package events

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"emcsrw/internal/bot/scheduler"
	"emcsrw/internal/database"
	"emcsrw/internal/shared"
	"emcsrw/pkg/api"
	"emcsrw/pkg/api/oapi"
	"emcsrw/pkg/config"
	"emcsrw/pkg/utils"
	"emcsrw/pkg/utils/collections"
	"emcsrw/pkg/utils/discordutil"
	"emcsrw/pkg/utils/logutil"

	"github.com/bwmarrin/discordgo"
	"github.com/samber/lo"
	"github.com/samber/lo/parallel"
)

// Max amount of messages to fetch from news channel during its scheduled task.
// This should usually be set to a high number, enough to cover at least a few days/weeks of news depending on activity.
const NEWS_CHANNEL_MAX_FETCH = 500

// VoteParty notification tracking.
var vpThresholds = [...]int{500, 300, 150, 50}
var vpNotified = make(map[int]bool) // Key is each threshold, value is whether notified or not.
var vpLastRemaining int
var vpLastCheck time.Time

// Prevents running tasks more than once if OnReady is *somehow* called multiple times.
var readyOnce sync.Once

func OnReady(s *discordgo.Session, r *discordgo.Ready) {
	logutil.Logf(logutil.BLUE, "Logged in as: %s\n", s.State.User.Username)
	readyOnce.Do(func() {
		mdb, err := database.Get(shared.ACTIVE_MAP)
		if err != nil {
			logutil.Printf(logutil.RED, "\n[OnReady]: wtf happened? error fetching db:\n%v", err)
			return
		}

		scheduler.Instance.Schedule("DataUpdate", func() { dataUpdateTask(s, mdb) }, true, time.Minute)
		scheduler.Instance.Schedule("ServerInfo", func() { serverInfoTask(s, mdb) }, true, 30*time.Second)
		scheduler.Instance.Schedule("FallingTowns", func() { fallingTownsTask(mdb) }, true, 90*time.Second)
		if run, _ := config.ParseEnviroVar[bool]("RUN_ALLIANCE_MAINTENANCE_TASK"); run == true {
			scheduler.Instance.Schedule("AllianceMaintenance", func() { allianceMaintenanceTask(s, mdb) }, true, time.Hour)
		}

		if cid, err := config.GetEnviroVar("NEWS_CHANNEL_ID"); err == nil {
			scheduler.Instance.Schedule("NewsEntries", func() { newsTask(s, cid, mdb) }, true, 2*time.Minute)
		} else {
			logutil.Printf(logutil.YELLOW, "\nWARN | NEWS_CHANNEL_ID not set. Skipped scheduling of news retrieval task.\n")
		}

		// TODO: Create a scheduled task that loops through alliances, removing nations that no longer exist.
	})
}

func UpdateData(mdb *database.Database) (
	towns map[string]oapi.TownInfo, staleTowns map[string]oapi.TownInfo,
	townless, residents oapi.EntityList, err error,
) {
	townStore, err := database.GetStore(mdb, database.TOWNS_STORE)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	nationStore, err := database.GetStore(mdb, database.NATIONS_STORE)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	entityStore, err := database.GetStore(mdb, database.ENTITIES_STORE)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	playerStore, err := database.GetStore(mdb, database.PLAYERS_STORE)
	if err != nil {
		return nil, nil, nil, nil, err
	}

	staleTowns = townStore.Entries()
	logutil.Printf(logutil.FAINT, "DEBUG | Stale towns: %d", len(staleTowns))

	townList, err := townStore.OverwriteFunc(false, true, func() (map[string]oapi.TownInfo, error) {
		res, err := api.QueryAllTowns()
		if err != nil {
			return nil, err
		}

		return lo.SliceToMap(res, func(t oapi.TownInfo) (string, oapi.TownInfo) {
			return t.UUID, t
		}), nil
	})
	if err != nil {
		return townList, staleTowns, nil, nil, err
	}

	//#region ============ GATHER DATA USING TOWNS ============
	residentEntities, nationEntities := make(oapi.EntityList), make(oapi.EntityList)
	for _, t := range townList {
		for _, r := range t.Residents {
			residentEntities[r.UUID] = r.Name
		}
		if t.Nation.UUID != nil {
			nationEntities[*t.Nation.UUID] = *t.Nation.Name
		}
	}

	entityStore.SetKeyFunc("residentlist", func() (entities oapi.EntityList, err error) {
		return residentEntities, nil
	})

	nationList, _ := nationStore.OverwriteFunc(false, true, func() (map[string]oapi.NationInfo, error) {
		uuids := lo.Keys(nationEntities)
		res, _, _ := oapi.QueryNations(uuids...).ExecuteConcurrent()
		return lo.SliceToMap(res, func(n oapi.NationInfo) (string, oapi.NationInfo) {
			return n.UUID, n
		}), nil
	})
	//#endregion

	//#region ============ SPLIT RESIDENTS & TOWNLESS INTO SEPERATE LISTS ============
	players, err := oapi.QueryList(oapi.ENDPOINT_PLAYERS).Execute()
	if err != nil {
		return townList, staleTowns, nil, residentEntities, err
	}

	townlessEntities, _ := entityStore.SetKeyFunc("townlesslist", func() (oapi.EntityList, error) {
		entities := lo.FilterMap(players, func(p oapi.Entity, _ int) (oapi.Entity, bool) {
			_, ok := residentEntities[p.UUID]
			return p, !ok
		})

		return lo.SliceToMap(entities, func(p oapi.Entity) (string, string) {
			return p.UUID, p.Name
		}), nil
	})
	//#endregion

	//#region Populate player store with basic player info
	resTownLookup := oapi.BuildResLookup(townList)
	resNationLookup := oapi.BuildResLookup(nationList)

	playerStore.OverwriteFunc(false, true, func() (map[string]database.BasicPlayer, error) {
		playersMap := make(map[string]database.BasicPlayer)
		for uuid, name := range townlessEntities {
			playersMap[uuid] = database.NewBasicPlayer(uuid, name)
		}
		for uuid, name := range residentEntities {
			bp := database.NewBasicPlayer(uuid, name)
			rank := database.RankTypeResident

			// Get player town by their UUID. While the town should always exist, this
			// prevents a potential panic and keeps them townless in that case.
			if t, ok := resTownLookup[uuid]; ok {
				bp.Town = &t.Entity
				if t.Mayor.UUID == uuid {
					rank = database.RankTypeMayor
				}

				if t.Nation.UUID != nil {
					bp.Nation = &oapi.Entity{Name: *t.Nation.Name, UUID: *t.Nation.UUID}
					if n, ok := resNationLookup[uuid]; ok && n.King.UUID == uuid {
						rank = database.RankTypeLeader
					}
				}
			}

			bp.Rank = &rank
			playersMap[uuid] = bp
		}

		return playersMap, nil
	})
	//#endregion

	logutil.Printf(logutil.FAINT, "\nDEBUG | Towns: %d, Nations: %d", len(townList), len(nationList))
	logutil.Printf(logutil.FAINT, "\nDEBUG | Total Players: %d, Residents: %d, Townless: %d", len(players), len(residentEntities), len(townlessEntities))
	return townList, staleTowns, townlessEntities, residentEntities, err
}

// #region DB store update tasks
func dataUpdateTask(s *discordgo.Session, mdb *database.Database) {
	logutil.Space()
	logutil.Logln(logutil.BLUEBG, "[OnReady]: Running DataUpdate task...")

	start := time.Now()
	townList, staleTownList, townless, residents, err := UpdateData(mdb)

	logutil.Space() // use \n without log.Printf messing up date/time
	if err != nil {
		logutil.Logln(logutil.REDBG, "[OnReady]: Failed DataUpdate task:")
		logutil.Printf(logutil.RED, "%s\n", err)
	} else {
		elapsed := utils.FormatElapsed(time.Since(start))
		logutil.Logf(logutil.GREEN, "[OnReady]: Finished DataUpdate task. Took: %s\n", elapsed)
	}

	//#region Send town and player flow events
	towns := lo.MapToSlice(townList, func(_ string, t oapi.TownInfo) oapi.TownInfo { return t })
	staleTowns := lo.MapToSlice(staleTownList, func(_ string, t oapi.TownInfo) oapi.TownInfo { return t })

	cid, err := config.GetEnviroVar("TFLOW_CHANNEL_ID")
	if err == nil {
		// TODO: ADD SOME SORT OF CHECK SO THEY CANT USE EMCS TO SPAM RANDOM CHANNELS!!!
		// Town flow event notifications sent to channel TFLOW_CHANNEL_ID.
		TrySendCreatedNotif(s, cid, towns, staleTowns)
		TrySendRenamedNotif(s, cid, townList, staleTowns)
		//TrySendRuinedNotif(s, cid, townList, staleTowns)
		TrySendDeletedNotif(s, cid, towns, staleTowns)
	} else if !ShuttingDown.Load() {
		logutil.Printf(logutil.YELLOW, "\nWARN | TFLOW_CHANNEL_ID not set. Skipping town flow event notifications.\n")
	}

	cid, err = config.GetEnviroVar("PFLOW_CHANNEL_ID")
	if err == nil {
		// Player flow event notifications sent to channel PFLOW_CHANNEL_ID.
		TrySendLeftJoinedNotif(s, cid, towns, staleTowns, townless, residents)
	} else if !ShuttingDown.Load() {
		logutil.Printf(logutil.YELLOW, "\nWARN | PFLOW_CHANNEL_ID not set. Skipping player flow event notifications.\n")
	}
	//#endregion
}

func fallingTownsTask(mdb *database.Database) {
	logutil.Space()
	logutil.Logln(logutil.BLUEBG, "[OnReady]: Running FallingTowns task...")

	start := time.Now()

	fallingTownsStore, err := database.GetStore(mdb, database.FALLING_TOWNS_STORE)
	if err == nil {
		_, err = fallingTownsStore.OverwriteFunc(true, true, func() (map[database.MayorUUID]database.FallingTown, error) {
			fallingTownsMap, err := database.ComputeFallingTowns(mdb, database.FALLING_TFRAME)
			if err != nil {
				return fallingTownsMap, err
			}

			return fallingTownsMap, nil
		})
	}

	logutil.Space() // use \n without log.Printf messing up date/time
	if err != nil {
		logutil.Logln(logutil.REDBG, "[OnReady]: Failed FallingTowns task:")
		logutil.Printf(logutil.RED, "%s\n", err)
	} else {
		elapsed := utils.FormatElapsed(time.Since(start))
		logutil.Logf(logutil.GREEN, "[OnReady]: Finished FallingTowns task. Took: %s\n", elapsed)
	}
}

func serverInfoTask(s *discordgo.Session, mdb *database.Database) {
	serverStore, err := database.GetStore(mdb, database.SERVER_STORE)
	if err != nil {
		logutil.Printf(logutil.RED, "\nERR | cannot schedule ServerInfo task:\n\t%s", err)
		return
	}
	if info, err := serverStore.SetKeyFunc("info", func() (oapi.ServerInfo, error) {
		info, err := oapi.QueryServer().Execute()
		return info, err
	}); err == nil {
		cid, err := config.GetEnviroVar("VP_CHANNEL_ID")
		if err == nil {
			TrySendVotePartyNotif(s, cid, info.VoteParty)
		} else if !ShuttingDown.Load() {
			logutil.Printf(logutil.YELLOW, "\nWARN | VP_CHANNEL_ID not set. Skipping VoteParty notifications.\n")
		}

		if err := serverStore.WriteSnapshot(); err != nil {
			logutil.Printf(logutil.RED, "\nERR | server store failed to write snapshot:\n\t%s", err)
		}
	}
}

func allianceMaintenanceTask(s *discordgo.Session, mdb *database.Database) {
	logutil.Space()
	logutil.Logln(logutil.BLUEBG, "[OnReady]: Running AllianceMaintenance task...")

	start := time.Now()

	allianceStore, err := database.GetStore(mdb, database.ALLIANCES_STORE)
	if err == nil {
		// Notify reps of inactive alliances (>30d without update) that haven't already received a reminder.
		inactiveThreshold := time.Now().Add(-30 * 24 * time.Hour)
		inactiveAlliances := allianceStore.FindAll(func(a database.Alliance) bool {
			return a.IsInactive(inactiveThreshold) && !a.HasReminderSince(inactiveThreshold)
		})
		for _, a := range inactiveAlliances {
			NotifyInactiveAlliance(s, mdb, a)
		}
	}

	logutil.Space() // use \n without log.Printf messing up date/time
	if err != nil {
		logutil.Logln(logutil.REDBG, "[OnReady]: Failed AllianceMaintenance task:")
		logutil.Printf(logutil.RED, "%s\n", err)
	} else {
		elapsed := utils.FormatElapsed(time.Since(start))
		logutil.Logf(logutil.GREEN, "[OnReady]: Finished AllianceMaintenance task. Took: %s\n", elapsed)
	}
}

// Attempts to DM the representative of an inactive alliance with a maintenance notification which occurs monthly.
// If the DM fails, it will notify editors that the user cannot be reached.
func NotifyInactiveAlliance(s *discordgo.Session, mdb *database.Database, a database.Alliance) {
	if a.RepresentativeID == nil {
		return
	}

	// Try to open a DM with the user representing the alliance.
	dmChannel, err := s.UserChannelCreate(*a.RepresentativeID)
	if err != nil {
		logutil.Printf(logutil.YELLOW, "\nWARN | Could not create DM channel for %s representing %s:\n\t%s", *a.RepresentativeID, a.Identifier, err)
		// TODO: Notify editors that the user cannot be reached if the DM fails.
		return
	}

	allianceList := fmt.Sprintf("- *%s / %s*", a.Identifier, a.Label)

	// TODO: In future, include more .env values, including DISCORD_SERVER_NAME, etc.
	// Related: https://github.com/EarthMC-Toolkit/EMCS-Rewritten/issues/7
	allianceLink, err := config.GetEnviroVar("ALLIANCE_EDITING_CHANNEL_ID")
	if err == nil {
		allianceLink = fmt.Sprintf("<#%s>", allianceLink)
	} else {
		allianceLink = "#alliance-editing"
	}

	nextReminderUnix := time.Now().Add(30 * 24 * time.Hour).Unix()
	msgContent := fmt.Sprintf(`## ⚠️ Monthly Representative Update ⚠️
The following alliance requires your attention: **%s**

No changes? Click the "All correct" button below to confirm; otherwise complete the following steps:

1. Join the [EMC Toolkit Development](%s) discord.
2. Head to %s or the appropriate alliance thread in #alliance-registry.
3. Report any changes to this alliance by comparing it with the one below.
	- **TIP**: Compare the alliance data below to your own records to find discrepancies or entries that need updating.

You will be next pinged <t:%d:R>.
If you no longer wish to represent an alliance, let an Editor know. Otherwise, the alliance will be considered for deletion.`,
		allianceList, discordutil.SERVER_INVITE_LINK, allianceLink, nextReminderUnix)

	now := uint64(time.Now().UnixMilli())
	customID := fmt.Sprintf("alliance_maintenance_all_correct:%d:%d", a.UUID, now)

	embed, _ := shared.NewAllianceEmbed(s, mdb, a, nil)
	b := discordutil.NewMessageBuilder().
		SetContent(msgContent).
		AddEmbed(embed).
		AddButton("All correct", discordgo.PrimaryButton, "", &discordgo.ComponentEmoji{Name: "👍"}, &customID)

	_, err = s.ChannelMessageSendComplex(dmChannel.ID, b.MessageData())
	if err != nil {
		// NOTE: Bot won't notify representatives in ALLIANCE_EDITING_CHANNEL_ID for now.
		logutil.Printf(logutil.YELLOW, "\nWARN | Could not send DM to %s representing %s:\n\t%s", *a.RepresentativeID, a.Identifier, err)
		// TODO: Notify editors that the user cannot be reached if the DM fails.

		return
	}

	// TODO: Save atomically; this DM uses an alliance snapshot from FindAll.
	// If the alliance is edited before SetAndSave, this snapshot can overwrite the newer edit.
	a.MarkReminderSent(&now)

	//#region Alliance Reminder Update
	allianceStore, err := database.GetStore(mdb, database.ALLIANCES_STORE)
	if err != nil {
		logutil.Printf(logutil.RED, "ERROR | could not get alliance store: %v", err)
		return
	}

	err = allianceStore.SetAndSave(strings.ToLower(a.Identifier), a)
	if err != nil {
		logutil.Printf(logutil.RED, "ERROR | could not save reminder for %s: %v", a.Identifier, err)
	}
	//#endregion
}

func newsTask(s *discordgo.Session, channelID string, mdb *database.Database) {
	newsStore, err := database.GetStore(mdb, database.NEWS_STORE)
	if err != nil {
		logutil.Printf(logutil.RED, "\nERR | cannot schedule NewsEntries task:\n\t%s", err)
		return
	}

	newsMsgs, err := discordutil.FetchMessages(s, channelID, NEWS_CHANNEL_MAX_FETCH)
	if err != nil {
		logutil.Printf(logutil.RED, "\nERR | news task failed to fetch messages:\n\t%s", err)
		return
	}

	entries := database.MessagesToNewsEntries(s, newsMsgs) // removes duplicate headlines
	if mdb.Name() == shared.SUPPORTED_MAPS.NOSTRA {
		for id, entry := range entries {
			// We don't want to include news from before Nostra release.
			if entry.Timestamp < shared.NOSTRA_RELEASE_TIMESTAMP {
				newsStore.Delete(id) // This is a no-op and just ensure we remove old entries if they somehow got in there before.
				continue
			}

			newsStore.Set(id, entry)
		}
	}

	if err := newsStore.WriteSnapshot(); err != nil {
		logutil.Printf(logutil.RED, "\nERR | news store failed to write snapshot:\n\t%s", err)
	}
}

//#endregion

// #region Channel notifs
// TODO: Increase sample size from 2 (last check and current) with a sliding window for better rate/ETA accuracy.
//
// For example, recording the last 15 minutes would be done using 15 samples, each sample at 60 second intervals.
func TrySendVotePartyNotif(s *discordgo.Session, channelID string, vp oapi.ServerVoteParty) {
	remaining := vp.NumRemaining

	var rate float64
	var eta float64
	if !vpLastCheck.IsZero() {
		deltaVotes := vpLastRemaining - remaining
		deltaMinutes := time.Since(vpLastCheck).Minutes()
		if deltaVotes > 0 && deltaMinutes > 0 {
			rate = float64(deltaVotes) / deltaMinutes
			eta = float64(remaining) / rate
		}
	}

	for _, threshold := range vpThresholds {
		if remaining <= threshold && !vpNotified[threshold] {
			content := fmt.Sprintf("VoteParty has less than `%d` votes remaining! Currently at `%d`.", threshold, remaining)
			if rate > 0 && eta > 0 {
				etaValue, etaUnit := utils.HumanizeDuration(eta)
				content += fmt.Sprintf(
					"\n\n:chart_with_upwards_trend: **Rate**: ~%.2f votes/min,\n:timer: **ETA**: %.1f %s",
					rate, etaValue, etaUnit,
				)
			}

			// Send notif to toolkit #voteparty channel and publish to followers.
			if msg, err := s.ChannelMessageSend(channelID, content); err == nil {
				s.ChannelMessageCrosspost(channelID, msg.ID)
			}

			vpNotified[threshold] = true
		}
	}

	// finished, reset notification statuses by emptying map.
	if remaining == 0 {
		vpNotified = make(map[int]bool)
	}

	vpLastRemaining = remaining
	vpLastCheck = time.Now()
}

func TrySendRenamedNotif(s *discordgo.Session, channelID string, towns map[string]oapi.TownInfo, staleTowns []oapi.TownInfo) {
	desc := make([]string, 0)
	for _, old := range staleTowns {
		cur, ok := towns[old.UUID]
		if !ok || cur.Name == old.Name {
			continue // skip if deleted or same name
		}

		spawn := cur.Coordinates.Spawn
		locationLink := fmt.Sprintf(
			"[%.0f, %.0f, %.0f](https://map.earthmc.net?x=%f&z=%f&zoom=5)",
			spawn.X, spawn.Y, spawn.Z, spawn.X, spawn.Z,
		)

		chunks := logutil.HumanizedSprintf("%s `%d`", shared.EMOJIS.CHUNK, cur.Size())
		balance := logutil.HumanizedSprintf("%s `%.0f`", shared.EMOJIS.GOLD_INGOT, cur.Bal())
		desc = append(desc, fmt.Sprintf(
			"`%s` was renamed to `%s`.\nLocated at %s.\nFounder: `%s` %sG %s Chunks",
			old.Name, cur.Name, locationLink, cur.Founder, balance, chunks,
		))
	}

	if len(desc) > 0 {
		_, err := s.ChannelMessageSendEmbed(channelID, &discordgo.MessageEmbed{
			Title:       fmt.Sprintf("Town Flow | Rename Events [%d]", len(desc)),
			Description: strings.Join(desc, "\n\n"),
			Color:       discordutil.AQUA,
		})
		if err != nil {
			logutil.Logf(logutil.RED, "error sending town flow rename event:\n\t%v", err)
		}
	}
}

func TrySendCreatedNotif(s *discordgo.Session, channelID string, towns []oapi.TownInfo, staleTowns []oapi.TownInfo) {
	diff, _ := collections.DifferenceBy(towns, staleTowns, func(t oapi.TownInfo) string {
		return t.UUID
	})

	count := len(diff)
	if count > 0 {
		desc := parallel.Map(diff, func(t oapi.TownInfo, _ int) string {
			spawn := t.Coordinates.Spawn
			locationLink := fmt.Sprintf("[%.0f, %.0f, %.0f](https://map.earthmc.net?x=%f&z=%f&zoom=5)", spawn.X, spawn.Y, spawn.Z, spawn.X, spawn.Z)

			chunks := logutil.HumanizedSprintf("%s `%d`", shared.EMOJIS.CHUNK, t.Size())
			balance := logutil.HumanizedSprintf("%s `%.0f`", shared.EMOJIS.GOLD_INGOT, t.Bal())

			openEmoji := lo.Ternary(t.Status.Open, shared.EMOJIS.CIRCLE_CHECK, shared.EMOJIS.CIRCLE_CROSS)
			outsidersEmoji := lo.Ternary(t.Status.CanOutsidersSpawn, shared.EMOJIS.CIRCLE_CHECK, shared.EMOJIS.CIRCLE_CROSS)

			return fmt.Sprintf(
				"`%s` was created. Located at %s.\nFounder: `%s` %sG %s Chunks %s Open %s Outsiders Can Spawn",
				t.Name, locationLink, t.Founder, balance, chunks, openEmoji, outsidersEmoji,
			)
		})

		_, err := s.ChannelMessageSendEmbed(channelID, &discordgo.MessageEmbed{
			Title:       fmt.Sprintf("Town Flow | Creation Events [%d]", count),
			Description: strings.Join(desc, "\n\n"),
			Color:       discordutil.GREEN,
		})
		if err != nil {
			logutil.Logf(logutil.RED, "error sending town flow creation event:\n\t%v", err)
		}
	}
}

// func TrySendRuinedNotif(s *discordgo.Session, channelID string, towns map[string]oapi.TownInfo, staleTowns []oapi.TownInfo) {
// 	staleRuined := lo.FilterSliceToMap(staleTowns, func(t oapi.TownInfo) (string, oapi.TownInfo, bool) {
// 		return t.UUID, t, t.Status.Ruined
// 	})

// 	ruined := lo.FilterMapToSlice(towns, func(_ string, t oapi.TownInfo) (oapi.TownInfo, bool) {
// 		_, wasRuined := staleRuined[t.UUID]
// 		return t, !wasRuined && t.Status.Ruined
// 	})

// 	// Sort by oldest RuinedAt (aka least amount of time until deletion)
// 	slices.SortFunc(ruined, func(a, b oapi.TownInfo) int {
// 		return cmp.Compare(*a.Timestamps.RuinedAt, *b.Timestamps.RuinedAt)
// 	})

// 	count := len(ruined)
// 	if count > 0 {
// 		desc := parallel.Map(ruined, func(t oapi.TownInfo, _ int) string {
// 			chunks := logutil.HumanizedSprintf("%s `%d`", shared.EMOJIS.CHUNK, t.Size())
// 			balance := logutil.HumanizedSprintf("%s `%.0f`", shared.EMOJIS.GOLD_INGOT, t.Bal())

// 			ruinedTs := *t.Timestamps.RuinedAt
// 			ruinedTime := time.UnixMilli(int64(*t.Timestamps.RuinedAt))
// 			after72h := ruinedTime.Add(72 * time.Hour)

// 			nextNewDay := time.Date(after72h.Year(), after72h.Month(), after72h.Day(), 11, 0, 0, 0, time.UTC)
// 			if !nextNewDay.After(after72h) {
// 				nextNewDay = nextNewDay.Add(24 * time.Hour)
// 			}

// 			spawn := t.Coordinates.Spawn
// 			locationLink := fmt.Sprintf(
// 				"[%.0f, %.0f, %.0f](https://map.earthmc.net?x=%f&z=%f&zoom=5)",
// 				spawn.X, spawn.Y, spawn.Z, spawn.X, spawn.Z,
// 			)

// 			return fmt.Sprintf(
// 				"`%s` fell into ruin <t:%d:R> at %s. %s %s\nDeletion on `%s` (<t:%d:R>).",
// 				t.Name, ruinedTs/1000, locationLink, balance, chunks,
// 				utils.FormatTime(nextNewDay), nextNewDay.Unix(),
// 			)
// 		})

// 		_, err := s.ChannelMessageSendEmbed(channelID, &discordgo.MessageEmbed{
// 			Title:       fmt.Sprintf("Town Flow | Ruin Events [%d]", count),
// 			Description: strings.Join(desc, "\n\n"),
// 			Color:       discordutil.DARK_GOLD,
// 		})
// 		if err != nil {
// 			logutil.Logf(logutil.RED, "error sending town flow ruin event:\n\t%v", err)
// 		}
// 	}
// }

func TrySendDeletedNotif(s *discordgo.Session, channelID string, towns []oapi.TownInfo, staleTowns []oapi.TownInfo) {
	diff, _ := collections.DifferenceBy(staleTowns, towns, func(t oapi.TownInfo) string {
		return t.UUID
	})

	count := len(diff)
	if count > 0 {
		desc := parallel.Map(diff, func(t oapi.TownInfo, _ int) string {
			spawn := t.Coordinates.Spawn
			locationLink := fmt.Sprintf("[%.0f, %.0f, %.0f](https://map.earthmc.net?x=%f&z=%f&zoom=5)", spawn.X, spawn.Y, spawn.Z, spawn.X, spawn.Z)

			chunks := logutil.HumanizedSprintf("%s `%d`", shared.EMOJIS.CHUNK, t.Size())
			balance := logutil.HumanizedSprintf("%s `%.0f`", shared.EMOJIS.GOLD_INGOT, t.Bal())
			return fmt.Sprintf(
				"`%s` was deleted. Located at %s.\nFounder: `%s` %s %s",
				t.Name, locationLink, t.Founder, balance, chunks,
			)
		})

		_, err := s.ChannelMessageSendEmbed(channelID, &discordgo.MessageEmbed{
			Title:       fmt.Sprintf("Town Flow | Deletion Events [%d]", count),
			Description: strings.Join(desc, "\n\n"),
			Color:       discordutil.RED,
		})
		if err != nil {
			logutil.Logf(logutil.RED, "error sending town flow fall event(s):\n\t%v", err)
		}
	}
}

func TrySendLeftJoinedNotif(
	s *discordgo.Session, channelID string,
	towns, staleTowns []oapi.TownInfo,
	townless, residents oapi.EntityList,
) {
	left, joined := CalcLeftJoined(towns, staleTowns, townless, residents)
	if (len(left) + len(joined)) < 1 {
		return
	}

	leftField := fmt.Sprintf("%s Became a nomad [%d]", shared.EMOJIS.EXIT, len(left))
	joinedField := fmt.Sprintf("%s Became a resident [%d]", shared.EMOJIS.ENTRY, len(joined))

	title := "Player Flow | Town Join/Leave Events"
	embed := discordutil.NewEmbedBuilder(&discordutil.DARK_GREEN, &title, nil, nil)
	embed.SetFields(
		discordutil.NewEmbedField(leftField, strings.Join(left, "\n\n"), true),
		discordutil.NewEmbedField(joinedField, strings.Join(joined, "\n\n"), true),
	)

	s.ChannelMessageSendEmbed(channelID, embed.Build())
}

//#endregion

func CalcLeftJoined(towns, staleTowns []oapi.TownInfo, townless, residents oapi.EntityList) (left, joined []string) {
	// For resident -> town lookup (stale)
	staleResMap := make(map[string]oapi.TownInfo)
	for _, t := range staleTowns {
		for _, r := range t.Residents {
			staleResMap[r.UUID] = t
		}
	}

	// For resident -> town lookup (fresh not stale)
	resMap := make(map[string]oapi.TownInfo)
	for _, t := range towns {
		for _, r := range t.Residents {
			resMap[r.UUID] = t
		}
	}

	nationName := func(t oapi.TownInfo) string {
		if t.Nation.Name != nil {
			return *t.Nation.Name
		}
		return "No Nation"
	}

	// who left
	for uuid, town := range staleResMap {
		if _, ok := resMap[uuid]; !ok {
			name, ok := townless[uuid]
			if !ok {
				continue // Left a town but not townless. Likely purged?
			}

			left = append(left, logutil.HumanizedSprintf(
				"`%s` left %s (**%s**)\nMayor: `%s`, Balance: `%.0f` %s",
				name, town.Name, nationName(town),
				town.Mayor.Name, town.Bal(), shared.EMOJIS.GOLD_INGOT,
			))
		}
	}

	// who joined
	for uuid, town := range resMap {
		if _, ok := staleResMap[uuid]; !ok {
			name := residents[uuid]
			joined = append(joined, logutil.HumanizedSprintf(
				"`%s` joined %s (**%s**)\nMayor: `%s`, Balance: `%.0f` %s",
				name, town.Name, nationName(town),
				town.Mayor.Name, town.Bal(), shared.EMOJIS.GOLD_INGOT,
			))
		}
	}

	return
}
