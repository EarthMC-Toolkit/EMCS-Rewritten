package slashcommands

import (
	"bytes"
	"cmp"
	"emcsrw/internal/database"
	"emcsrw/internal/shared"
	"emcsrw/pkg/config"
	"emcsrw/pkg/utils/collections"
	"emcsrw/pkg/utils/discordutil"
	"emcsrw/pkg/utils/logutil"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/samber/lo"
)

// TODO: These should probably be config/env vars instead of hardcoded.
const EDITOR_ROLE = "966359842417705020"
const SR_EDITOR_ROLE = "1143253762039873646"
const ALLIANCE_BACKUP_CHANNEL = "1438592337335947314"

var allianceInputOpt = discordutil.AutocompleteStringOption("identifier", "The alliance's identifier/short name.", 3, 16, true)

type AllianceCommand struct{}

func (cmd AllianceCommand) Name() string { return "alliance" }
func (cmd AllianceCommand) Description() string {
	return "Query a single alliance or navigate through existing alliances."
}

func (cmd AllianceCommand) Options() []AppCommandOpt {
	return []AppCommandOpt{
		discordutil.SubcommandOption("list", "Sends a paginator enabling navigation through all registered alliances."),
		discordutil.SubcommandOption("query", "Query information about an alliance (meganation, organisation or pact).", allianceInputOpt),
		discordutil.SubcommandOption("nations", "Sends a list of all nations in an alliance. Useful for viewing a large alliance.", allianceInputOpt),
		discordutil.SubcommandOption("score", "Provides a breakdown of this alliance's score, which affects its rank.", allianceInputOpt),
		discordutil.SubcommandOption("create", "Create an alliance. EDITORS ONLY"),
		discordutil.SubcommandOption("disband", "Disband an alliance. EDITORS ONLY", allianceInputOpt),
		discordutil.SubcommandGroupOption("update", "Add/remove info to/from an alliance. EDITORS ONLY",
			discordutil.SubcommandOption("multi", "Add/remove >=1 nation(s) from >=1 alliances at once."),
			discordutil.SubcommandOption("nations", "Add/remove >=1 nation(s) from a single alliance.", allianceInputOpt),
			discordutil.SubcommandOption("leaders", "Add/remove leaders from an alliance.", allianceInputOpt),
		),
		discordutil.SubcommandGroupOption("edit", "Bulk overwrite info of an alliance. EDITORS ONLY",
			discordutil.SubcommandOption("functional", "Edit alliance fields that are required for basic functionality.", allianceInputOpt),
			discordutil.SubcommandOption("optional", "Edit alliance fields that are not tied to its functionality.", allianceInputOpt),
		),
	}
}

func (cmd AllianceCommand) Execute(s *discordgo.Session, i *discordgo.InteractionCreate) error {
	cdata := i.ApplicationCommandData()
	opt := cdata.GetOption("query")
	if opt != nil {
		if err := discordutil.DeferReply(s, i.Interaction); err != nil {
			return err
		}

		return queryAlliance(s, i.Interaction, cdata)
	}

	if opt = cdata.GetOption("nations"); opt != nil {
		if err := discordutil.DeferReply(s, i.Interaction); err != nil {
			return err
		}

		return queryAllianceNations(s, i.Interaction, cdata)
	}

	// Don't defer for these as they may call OpenModal which would throw Unknown Interaction.
	if opt = cdata.GetOption("update"); opt != nil {
		return editAlliance(s, i.Interaction)
	}
	if opt = cdata.GetOption("edit"); opt != nil {
		return editAlliance(s, i.Interaction)
	}
	if opt = cdata.GetOption("create"); opt != nil {
		return createAlliance(s, i.Interaction)
	}

	// The following may take a while and are safe to defer as they are slash commands.
	if err := discordutil.DeferReply(s, i.Interaction); err != nil {
		return err
	}
	if opt = cdata.GetOption("score"); opt != nil {
		return queryAllianceScore(s, i.Interaction, cdata)
	}
	if opt = cdata.GetOption("list"); opt != nil {
		return listAlliances(s, i.Interaction)
	}
	if opt = cdata.GetOption("disband"); opt != nil {
		return disbandAlliance(s, i.Interaction, cdata)
	}

	return nil
}

// TODO: Getting store and looping through entries every filter/keypress could become costly?
func (cmd AllianceCommand) HandleAutocomplete(s *discordgo.Session, i *discordgo.Interaction) error {
	cdata := i.ApplicationCommandData()
	if len(cdata.Options) == 0 {
		return nil
	}

	// top-level sub cmd or group
	subCmd := cdata.Options[0]
	switch subCmd.Name {
	case "update":
		fallthrough
	case "edit":
		fallthrough
	case "disband":
		fallthrough
	case "score":
		fallthrough
	case "nations":
		fallthrough
	case "query":
		return allianceIdentifierAutocomplete(s, i, cdata)
	}

	return nil
}

func (cmd AllianceCommand) HandleModal(s *discordgo.Session, i *discordgo.Interaction, customID string) error {
	if err := discordutil.DeferReply(s, i); err != nil {
		return err
	}

	if customID == "alliance_creator" {
		err := handleAllianceCreatorModal(s, i)
		if err != nil {
			discordutil.ReplyWithError(s, i, err)
			return err
		}
	}

	mdb, err := database.Get(shared.ACTIVE_MAP)
	if err != nil {
		return err
	}

	if strings.HasPrefix(customID, "alliance_editor") {
		allianceStore, err := database.GetStore(mdb, database.ALLIANCES_STORE)
		if err != nil {
			return err
		}

		if customID == "alliance_editor_multi" {
			err := handleAllianceEditorModalMultiUpdate(s, i, allianceStore)
			if err != nil {
				discordutil.ReplyWithError(s, i, err)
			}

			return err
		}

		prefix, ident, _ := strings.Cut(customID, "@")
		alliance, err := allianceStore.Get(strings.ToLower(ident))
		if err != nil {
			discordutil.FollowupContent(s, i, fmt.Sprintf("Could not find alliance by identifier: `%s`.", ident), true)
			return err
		}

		if prefix == "alliance_editor_functional" {
			err := handleAllianceEditorModalFunctional(s, i, mdb, allianceStore, alliance)
			if err != nil {
				discordutil.ReplyWithError(s, i, err)
				return err
			}
		}
		if prefix == "alliance_editor_optional" {
			err := handleAllianceEditorModalOptional(s, i, mdb, allianceStore, alliance)
			if err != nil {
				discordutil.ReplyWithError(s, i, err)
				return err
			}
		}
		if prefix == "alliance_editor_nations" {
			err := handleAllianceEditorModalNationsUpdate(s, i, mdb, allianceStore, alliance)
			if err != nil {
				discordutil.ReplyWithError(s, i, err)
				return err
			}
		}
		if prefix == "alliance_editor_leaders" {
			err := handleAllianceEditorModalLeadersUpdate(s, i, mdb, allianceStore, alliance)
			if err != nil {
				discordutil.ReplyWithError(s, i, err)
				return err
			}
		}
	}

	return nil
}

func (cmd AllianceCommand) HandleButton(s *discordgo.Session, i *discordgo.Interaction, customID string) error {
	if strings.HasPrefix(customID, "alliance_maintenance_all_correct:") {
		return handleAllCorrectButton(s, i, customID)
	}

	return nil
}

// Handle when user clicks "All correct" button via the monthly alliance maintenance report that is sent to them.
func handleAllCorrectButton(s *discordgo.Session, i *discordgo.Interaction, customID string) error {
	data, found := strings.CutPrefix(customID, "alliance_maintenance_all_correct:")
	if !found {
		return fmt.Errorf("invalid customID format") // Shouldn't rly happen because we checked HasPrefix() before calling this function.
	}
	parts := strings.Split(data, ":")
	if len(parts) != 2 {
		return fmt.Errorf("invalid customID format: expected alliance UUID and reminder timestamp")
	}

	allianceUUID, err := strconv.ParseUint(parts[0], 10, 64)
	if err != nil {
		return fmt.Errorf("invalid alliance UUID in customID: %w", err)
	}
	reminderTimestamp, err := strconv.ParseUint(parts[1], 10, 64)
	if err != nil {
		return fmt.Errorf("invalid reminder timestamp in customID: %w", err)
	}

	allianceStore, err := database.GetStoreForMap(shared.ACTIVE_MAP, database.ALLIANCES_STORE)
	if err != nil {
		// discordutil.SendReply(s, i, &discordgo.InteractionResponseData{
		// 	Content: fmt.Sprintf("Failed to get alliance store: %v", err),
		// 	Flags:   discordgo.MessageFlagsEphemeral,
		// })
		return err
	}

	a, err := allianceStore.Find(func(a database.Alliance) bool {
		return a.UUID == allianceUUID
	})
	if err != nil {
		content := fmt.Sprintf("I cannot update that alliance as it no longer exists.")
		content += fmt.Sprintf("If this doesn't seem correct, please join the [EMC Toolkit](%s) discord and report it to an Editor.", discordutil.SERVER_INVITE_LINK)
		discordutil.SendReply(s, i, &discordgo.InteractionResponseData{
			Content: content,
			Flags:   discordgo.MessageFlagsEphemeral,
		})
		return nil
	}

	if a.MaintenanceReminderTimestamp == nil || *a.MaintenanceReminderTimestamp != reminderTimestamp {
		discordutil.SendReply(s, i, &discordgo.InteractionResponseData{
			Content: "This reminder belongs to an older monthly update cycle. Please use the newest reminder.",
			Flags:   discordgo.MessageFlagsEphemeral,
		})
		return nil
	}

	clickerID := discordutil.InteractionAuthor(i).ID
	if a.RepresentativeID == nil || *a.RepresentativeID != clickerID {
		discordutil.SendReply(s, i, &discordgo.InteractionResponseData{
			Content: "Only the alliance's current representative can confirm its status.",
			Flags:   discordgo.MessageFlagsEphemeral,
		})
		return nil
	}

	inactiveThreshold := time.Now().Add(-30 * 24 * time.Hour)
	if !a.IsInactive(inactiveThreshold) {
		discordutil.SendReply(s, i, &discordgo.InteractionResponseData{
			Content: "This alliance has been updated less than 30 days ago.",
			Flags:   discordgo.MessageFlagsEphemeral,
		})
		return nil
	}

	a.MarkUpdated() // Set the alliance's updated timestamp to now.

	// Save the updated alliance back to the store and immediately persist it to disk.
	if err := allianceStore.SetAndSave(strings.ToLower(a.Identifier), *a); err != nil {
		logutil.Printf(logutil.RED, "ERROR | failed to update alliance with all correct button: %v\t\n", err)

		// TODO: Probably want to notify the editors too.
		discordutil.SendReply(s, i, &discordgo.InteractionResponseData{
			Content: "Failed to update alliance due to a write error. Please try again later.",
			Flags:   discordgo.MessageFlagsEphemeral,
		})
		return err
	}

	confirmedButton := discordutil.Button("Status updated.", discordgo.SuccessButton, &discordgo.ComponentEmoji{Name: "✅"}, "", customID)
	confirmedButton.Disabled = true
	if err := discordutil.UpdateComponent(s, i, &discordgo.InteractionResponseData{
		Content:    i.Message.Content,
		Embeds:     i.Message.Embeds,
		Components: []discordgo.MessageComponent{discordutil.ButtonActionRow(confirmedButton)},
	}); err != nil {
		logutil.Printf(logutil.RED, "ERROR | failed to update interaction component: %v\t\n", err)
		return err
	}

	// Notify editors
	cid, err := config.GetEnviroVar("ALLIANCE_NOTIFS_CHANNEL_ID")
	if err != nil {
		logutil.Printf(logutil.YELLOW, "\nWARN | ALLIANCE_NOTIFS_CHANNEL_ID not set. User %s confirmed that their alliance (%s) is updated.\n", clickerID, a.Identifier)
		return err
	}

	reminderSentUnix := int64(reminderTimestamp) / 1000
	reminderExpiresUnix := reminderSentUnix + int64((30 * 24 * time.Hour).Seconds())
	_, err = s.ChannelMessageSend(cid, fmt.Sprintf("<@%s> confirmed that **%s** (`%s`) is updated.\nCycle: <t:%d:D> – <t:%d:D>\nConfirmed: <t:%d:F>",
		clickerID, a.Label, a.Identifier, // First line
		reminderSentUnix, reminderExpiresUnix, // Second line
		time.Now().Unix(), // Third line
	))
	return err
}

func allianceIdentifierAutocomplete(
	s *discordgo.Session, i *discordgo.Interaction,
	cdata discordgo.ApplicationCommandInteractionData,
) error {
	focused, ok := discordutil.GetFocusedValue[string](cdata.Options)
	if !ok {
		return fmt.Errorf("alliance autocomplete error: focused value could not be cast as string")
	}

	allianceStore, err := database.GetStoreForMap(shared.ACTIVE_MAP, database.ALLIANCES_STORE)
	if err != nil {
		return err
	}

	matches := []database.Alliance{}
	focusedTrimmed := strings.TrimSpace(focused)

	if focusedTrimmed == "" {
		// Sort alphabetically by Identifier.
		// TODO: Sort by alliance rank first instead. Need to cache ranks for that tho.
		alliances := allianceStore.ValuesSorted(func(a, b database.Alliance) int {
			return cmp.Compare(strings.ToLower(a.Identifier), strings.ToLower(b.Identifier))
		})

		matches = alliances
	} else {
		focusedLower := strings.ToLower(focusedTrimmed)
		matches = allianceStore.FindAll(func(a database.Alliance) bool {
			if a.Label != "" && strings.Contains(strings.ToLower(a.Label), focusedLower) {
				return true
			}
			if a.Identifier != "" && strings.Contains(strings.ToLower(a.Identifier), focusedLower) {
				return true
			}

			return false
		})
	}

	// truncate to Discord limit
	if len(matches) > discordutil.AUTOCOMPLETE_CHOICE_LIMIT {
		limit := min(len(matches), discordutil.AUTOCOMPLETE_CHOICE_LIMIT)
		matches = matches[:limit]
	}

	choices := discordutil.CreateAutocompleteChoices(matches, func(a database.Alliance, _ int) (string, string) {
		return fmt.Sprintf("%s | %s (%s)", a.Identifier, a.Label, a.Type.Colloquial()), a.Identifier
	})

	return s.InteractionRespond(i, &discordgo.InteractionResponse{
		Type: discordgo.InteractionApplicationCommandAutocompleteResult,
		Data: &discordgo.InteractionResponseData{
			Choices: choices,
		},
	})
}

func queryAlliance(s *discordgo.Session, i *discordgo.Interaction, cdata discordgo.ApplicationCommandInteractionData) error {
	mdb, err := database.Get(shared.ACTIVE_MAP)
	if err != nil {
		return err
	}

	allianceStore, err := database.GetStore(mdb, database.ALLIANCES_STORE)
	if err != nil {
		return err
	}

	ident := cdata.GetOption("query").GetOption("identifier").StringValue()
	alliance, err := allianceStore.Get(strings.ToLower(ident))
	if err != nil {
		_, err := discordutil.FollowupContent(s, i, fmt.Sprintf("Could not find alliance by identifier: `%s`.", ident), true)
		return err
	}

	rankInfo, err := database.GetRankInfo(alliance, mdb)
	if err != nil {
		_, err := discordutil.FollowupContent(s, i, fmt.Sprintf("Could not get rank of alliance by identifier: `%s`.", ident), true)
		return err
	}

	embed, components := shared.NewAllianceEmbed(s, mdb, *alliance, rankInfo)
	_, err = discordutil.Followup(s, i, &discordgo.WebhookParams{
		Embeds:     []*discordgo.MessageEmbed{embed},
		Components: components,
	})

	return err
}

func queryAllianceNations(s *discordgo.Session, i *discordgo.Interaction, cdata discordgo.ApplicationCommandInteractionData) error {
	mdb, err := database.Get(shared.ACTIVE_MAP)
	if err != nil {
		return err
	}

	allianceStore, err := database.GetStore(mdb, database.ALLIANCES_STORE)
	if err != nil {
		return err
	}

	ident := cdata.GetOption("nations").GetOption("identifier").StringValue() // input alliance name
	alliance, err := allianceStore.Get(strings.ToLower(ident))
	if err != nil {
		_, err := discordutil.FollowupContent(s, i, fmt.Sprintf("Could not find alliance by identifier: `%s`.", ident), true)
		return err
	}

	nationStore, err := database.GetStore(mdb, database.NATIONS_STORE)
	if err != nil {
		return err
	}

	//#region Merge own and child nations into a single list with puppet status.
	alliances := allianceStore.Values()
	nations := alliance.QueryAllNations(alliances, nationStore)
	nationsCount := len(nations)

	collections.KeySort(nations, []collections.KeySortOption[database.NationEntry]{
		{Compare: func(a, b database.NationEntry) bool { return a.Nation.NumResidents() > b.Nation.NumResidents() }},
		{Compare: func(a, b database.NationEntry) bool { return a.Nation.NumTowns() > b.Nation.NumTowns() }},
		{Compare: func(a, b database.NationEntry) bool { return a.Nation.Size() > b.Nation.Size() }},
	})
	//#endregion

	// Init paginator with X items per page. Pressing a btn will change the current page and call PageFunc again.
	perPage := 5
	paginator := discordutil.NewInteractionPaginator(s, i, nationsCount, perPage)

	paginator.PageFunc = func(curPage int, data *discordgo.InteractionResponseData) {
		start, end := paginator.CurrentPageBounds(nationsCount)

		nationStrings := []string{}
		for idx, entry := range nations[start:end] {
			n := entry.Nation

			towns := logutil.HumanizedSprintf("`%d`", n.NumTowns())
			residents := logutil.HumanizedSprintf("`%d` %s", n.NumResidents(), shared.EMOJIS.RESIDENT_PURPLE)
			balance := logutil.HumanizedSprintf("`%0.f` %s", n.Bal(), shared.EMOJIS.GOLD_INGOT)
			size := logutil.HumanizedSprintf("`%d` %s (Valued At `%d` %s)",
				n.Size(), shared.EMOJIS.CHUNK,
				n.LandValue(), shared.EMOJIS.GOLD_INGOT,
			)

			// convert ms to sec for Discord timestamp
			foundedStr := fmt.Sprintf("Founded <t:%d:R>", n.Timestamps.Registered/1000)
			//bonusStr := logutil.HumanizedSprintf("`%d` %s", n.Bonus(), shared.EMOJIS.CHUNK)

			name := fmt.Sprintf("**%s**", n.Name)
			if entry.Puppet {
				name += " (Puppet)"
			}

			nationStrings = append(nationStrings, fmt.Sprintf(
				"%d. %s • %s\nTowns/Residents: %s/%s\nSize: %s\nBalance: %s",
				start+idx+1, name, foundedStr, towns, residents, size, balance,
			))
		}

		pageStr := fmt.Sprintf("Page %d/%d", curPage+1, paginator.TotalPages())

		title := fmt.Sprintf("[%d] List of Nations | %s | %s", nationsCount, alliance.Label, pageStr)
		desc := strings.Join(nationStrings, "\n\n")

		embed := discordutil.NewEmbedBuilder(&discordutil.DARK_AQUA, &title, &desc, nil)
		data.Embeds = []*discordgo.MessageEmbed{embed.Build()}
	}

	return paginator.Start()
}

func queryAllianceScore(s *discordgo.Session, i *discordgo.Interaction, cdata discordgo.ApplicationCommandInteractionData) error {
	mdb, err := database.Get(shared.ACTIVE_MAP)
	if err != nil {
		return err
	}

	allianceStore, err := database.GetStore(mdb, database.ALLIANCES_STORE)
	if err != nil {
		return err
	}

	ident := cdata.GetOption("score").GetOption("identifier").StringValue()
	alliance, err := allianceStore.Get(strings.ToLower(ident))
	if err != nil {
		_, err := discordutil.FollowupContent(s, i, fmt.Sprintf("Could not find alliance by identifier: `%s`.", ident), true)
		return err
	}

	nationStore, err := database.GetStore(mdb, database.NATIONS_STORE)
	if err != nil {
		return err
	}

	WEIGHTS := database.DEFAULT_ALLIANCE_WEIGHTS

	alliancesRankInfo, _ := database.GetRankedAlliances(allianceStore, nationStore, WEIGHTS)
	rankInfo := alliancesRankInfo[alliance.UUID]

	residentsCalc := rankInfo.Stats.Residents * WEIGHTS.Residents
	residentsStr := logutil.HumanizedSprintf("Residents: `%.0f` * `%.1f` = **%.0f**",
		rankInfo.Stats.Residents, WEIGHTS.Residents, residentsCalc,
	)

	nationsCalc := rankInfo.Stats.Nations * WEIGHTS.Nations
	nationsStr := logutil.HumanizedSprintf("Nations: `%.0f` * `%.1f` = **%.0f**",
		rankInfo.Stats.Nations, WEIGHTS.Nations, nationsCalc,
	)

	townsCalc := rankInfo.Stats.Towns * WEIGHTS.Towns
	townsStr := logutil.HumanizedSprintf("Towns: `%.0f` * `%.1f` = **%.0f**",
		rankInfo.Stats.Towns, WEIGHTS.Towns, townsCalc,
	)

	valueCalc := rankInfo.Stats.LandValue * WEIGHTS.LandValue
	valueStr := logutil.HumanizedSprintf("Land Value: `%.0f` * `%.2f` = **%.0f**",
		rankInfo.Stats.LandValue, WEIGHTS.LandValue, valueCalc,
	)

	scoreStr := logutil.HumanizedSprintf("Total: `%.0f` + `%.0f` + `%.0f` + `%.0f` = **%.0f**",
		residentsCalc, nationsCalc, townsCalc, valueCalc, rankInfo.Score,
	)

	// normalizedStr := logutil.HumanizedSprintf("Normalized: `%.0f` / 2 = **%.0f**",
	// 	allianceRankInfo.Score*4, allianceRankInfo.Score,
	// )

	// TODO: Maybe include closest rival alliance and required score to surpass it.
	standingStr := logutil.HumanizedSprintf("This alliance has a score of **%.0f** which places it at rank **%d** out of **%d**.",
		rankInfo.Score, rankInfo.Rank, allianceStore.Count(),
	)

	title := fmt.Sprintf("Alliance Score Breakdown | `%s` | #%d", alliance.Identifier, rankInfo.Rank)
	desc := fmt.Sprintf("%s\n\n%s\n%s\n%s\n%s\n\n%s", standingStr,
		residentsStr, nationsStr, townsStr, valueStr,
		scoreStr, //normalizedStr,
	)

	embed := discordutil.NewEmbedBuilder(&discordutil.DARK_AQUA, &title, &desc, nil)
	_, err = discordutil.FollowupEmbeds(s, i, embed.Build())
	return err
}

func listAlliances(s *discordgo.Session, i *discordgo.Interaction) error {
	mdb, err := database.Get(shared.ACTIVE_MAP)
	if err != nil {
		return err
	}

	allianceStore, err := database.GetStore(mdb, database.ALLIANCES_STORE)
	if err != nil {
		return err
	}

	allianceCount := allianceStore.Count()
	if allianceCount == 0 {
		_, err := discordutil.EditReply(s, i, &discordgo.InteractionResponseData{
			Content: "No alliances seem to exist? Something may have gone wrong with the database or alliance store.",
		})

		return err
	}

	nationStore, err := database.GetStore(mdb, database.NATIONS_STORE)
	if err != nil {
		return err
	}

	entitiesStore, err := database.GetStore(mdb, database.ENTITIES_STORE)
	if err != nil {
		return err
	}

	reslist, _ := entitiesStore.Get("residentlist")
	townlesslist, _ := entitiesStore.Get("townlesslist")

	alliancesRankInfo, alliances := database.GetRankedAlliances(allianceStore, nationStore, database.DEFAULT_ALLIANCE_WEIGHTS)
	slices.SortFunc(alliances, func(a, b database.Alliance) int {
		// sort alliances via rankedAlliances map. lowest (best) rank first
		return cmp.Compare(alliancesRankInfo[a.UUID].Rank, alliancesRankInfo[b.UUID].Rank)
	})

	// Init paginator with X items per page. Pressing a btn will change the current page and call PageFunc again.
	perPage := 5
	paginator := discordutil.NewInteractionPaginator(s, i, allianceCount, perPage).
		WithTimeout(6 * time.Minute)

	paginator.PageFunc = func(curPage int, data *discordgo.InteractionResponseData) {
		start, end := paginator.CurrentPageBounds(allianceCount)

		pageAlliances := alliances[start:end]
		allianceStrings := make([]string, 0, len(pageAlliances))
		for idx, a := range pageAlliances {
			allianceName := a.Identifier
			if code := a.Optional.DiscordCode; code != nil {
				allianceName = fmt.Sprintf("[%s / %s](https://discord.gg/%s)", a.Identifier, a.Label, *code)
			} else {
				allianceName += fmt.Sprintf(" / %s", a.Label)
			}

			leaderStr := "`None`"
			leaders := a.LeaderNames(reslist, townlesslist)
			if err != nil {
				fmt.Printf("%s an error occurred getting leaders for alliance %s:\n%v", time.Now().Format(time.Stamp), a.Identifier, err)
				leaderStr = "`Unknown/Error`"
			} else if len(leaders) > 0 {
				leaderStr = strings.Join(lo.Map(leaders, func(leader string, _ int) string {
					return fmt.Sprintf("`%s`", leader)
				}), ", ")
			}

			representativeName := "`Unknown/Error`"
			repUser, err := s.User(*a.RepresentativeID)
			if err == nil {
				representativeName = repUser.Username
			}

			ownNations := nationStore.GetFromSet(a.OwnNations)

			childNationIds := a.ChildAlliances(alliances).NationIds()
			childNations := nationStore.GetFromSet(childNationIds)

			towns, residents, area, landVal := a.Stats(ownNations, childNations)
			allianceStrings = append(allianceStrings, fmt.Sprintf(
				"%d. %s (%s)\nLeader(s): %s\nRepresentative: `%s`\nNations: %s\nTowns: %s\nResidents: %s\nSize: %s", start+idx+1,
				allianceName, a.Type.Colloquial(), leaderStr, representativeName,
				logutil.HumanizedSprintf("`%d`", len(childNations)+len(ownNations)),
				logutil.HumanizedSprintf("`%d`", len(towns)),
				logutil.HumanizedSprintf("`%d`", residents),
				logutil.HumanizedSprintf("`%d` %s (Valued At `%d` %s)", area, shared.EMOJIS.CHUNK, landVal, shared.EMOJIS.GOLD_INGOT),
			))
		}

		pageStr := fmt.Sprintf("Page %d/%d", curPage+1, paginator.TotalPages())
		title := fmt.Sprintf("[%d] List of Alliances | %s", allianceCount, pageStr)
		desc := strings.Join(allianceStrings, "\n\n")

		embed := discordutil.NewEmbedBuilder(&discordutil.DARK_AQUA, &title, &desc, nil)
		data.Embeds = []*discordgo.MessageEmbed{embed.Build()}
	}

	return paginator.Start()
}

func sendAllianceBackup(s *discordgo.Session, i *discordgo.Interaction, a *database.Alliance, reason string) {
	allianceJSON, err := json.MarshalIndent(a, "", "  ")
	if err != nil {
		fmt.Printf("could not send backup of alliance '%s'. failed to marshal\n%v", a.Identifier, err)
	}

	content := fmt.Sprintf("Alliance `%s` was %s by **%s**. A backup has been created:", a.Identifier, reason, i.Member.User)
	embedName := fmt.Sprintf("%s_%d.json", a.Identifier, a.CreatedTimestamp())

	_, err = s.ChannelFileSendWithMessage(ALLIANCE_BACKUP_CHANNEL, content, embedName, bytes.NewReader(allianceJSON))
	if err != nil {
		fmt.Printf("could not send backup of alliance '%s'. channel send message failed\n%v", a.Identifier, err)
	}
}

func disbandAlliance(s *discordgo.Session, i *discordgo.Interaction, cdata discordgo.ApplicationCommandInteractionData) error {
	isSrEditor, _ := discordutil.HasRole(i.Member, SR_EDITOR_ROLE)
	if !isSrEditor && !discordutil.IsDev(i) {
		_, err := discordutil.EditReply(s, i, &discordgo.InteractionResponseData{
			Content: "Only senior editors can disband alliances.",
			Flags:   discordgo.MessageFlagsEphemeral,
		})

		return err
	}

	opt := cdata.GetOption("disband")
	ident := opt.GetOption("identifier").StringValue()

	allianceStore, err := database.GetStoreForMap(shared.ACTIVE_MAP, database.ALLIANCES_STORE)
	if err != nil {
		return err
	}

	a, _ := allianceStore.Find(func(a database.Alliance) bool {
		return strings.EqualFold(a.Identifier, ident)
	})
	if a == nil {
		_, err := discordutil.EditReply(s, i, &discordgo.InteractionResponseData{
			Content: fmt.Sprintf("Cannot disband alliance `%s` as it does not exist.", ident),
			Flags:   discordgo.MessageFlagsEphemeral,
		})

		return err
	}

	// Send disband notif and the alliance's json data to backup channel.
	sendAllianceBackup(s, i, a, "disbanded")
	if err = database.DisbandAlliances(allianceStore, *a); err != nil {
		return fmt.Errorf("failed to disband alliance '%s': %v", a.Identifier, err)
	}

	_, err = discordutil.EditReply(s, i, &discordgo.InteractionResponseData{
		Content: fmt.Sprintf("Successfully disbanded alliance `%s` aka `%s`.", a.Label, a.Identifier),
	})

	return err
}
