// List of message components: https://discord.com/developers/docs/components/reference#component-object-component-types
package events

import (
	"emcsrw/internal/bot/slashcommands"
	"emcsrw/internal/database"
	"emcsrw/internal/shared"
	"emcsrw/pkg/config"
	"emcsrw/pkg/utils/discordutil"
	"emcsrw/pkg/utils/logutil"
	"fmt"
	"log"
	"runtime/debug"
	"strings"

	"github.com/bwmarrin/discordgo"
)

func OnButtonInteractionCreate(s *discordgo.Session, i *discordgo.InteractionCreate) {
	defer func() {
		if err := recover(); err != nil {
			log.Printf("handler OnButtonInteractionCreate recovered from a panic.\n%v\n%s", err, debug.Stack())
			discordutil.ReplyWithPanicError(s, i.Interaction, err)
		}
	}()

	if i.Type != discordgo.InteractionMessageComponent {
		return
	}

	data := i.MessageComponentData()
	if data.ComponentType != discordgo.ButtonComponent {
		return
	}

	// Handle when user clicks "All correct" button during monthly alliance maintenance report
	if rest, ok := strings.CutPrefix(data.CustomID, "alliance_maintenance_all_correct:"); ok {

		// Get user and alliance ids
		ids := strings.SplitN(rest, ":", 2)
		uid, auuid := ids[0], ids[1]
		var clickerID string
		if i.User != nil {
			clickerID = i.User.ID
		} else if i.Member != nil && i.Member.User != nil {
			clickerID = i.Member.User.ID
		}

		// Get alliance
		mdb, err := database.Get(shared.ACTIVE_MAP)
		if err != nil {
			return
		}
		allianceStore, err := database.GetStore(mdb, database.ALLIANCES_STORE)
		if err != nil {
			return
		}
		allianceByUUID := allianceStore.EntriesFunc(func(a database.Alliance) string {
			return fmt.Sprintf("%d", a.UUID)
		})
		alliance := allianceByUUID[auuid]

		// Reply accordingly
		if clickerID != uid || *alliance.RepresentativeID != clickerID {
			discordutil.SendReply(s, i.Interaction, &discordgo.InteractionResponseData{
				Content: "You can't do it, duh.",
				Flags:   discordgo.MessageFlagsEphemeral,
			})
			return
		}

		alliance.SetUpdated()
		ident := alliance.Identifier
		allianceStore.Set(strings.ToLower(ident), alliance)

		err = allianceStore.WriteSnapshot()
		if err != nil {
			logutil.Printf(logutil.RED, "\nERR | error saving updated alliance '%s'. failed to write snapshot\n%v", ident, err)
			discordutil.SendReply(s, i.Interaction, &discordgo.InteractionResponseData{
				Content: "An error occurred saving alliance update to the database. Check the console.",
				Flags:   discordgo.MessageFlagsEphemeral,
			})
			return
		}

		discordutil.SendReply(s, i.Interaction, &discordgo.InteractionResponseData{
			Content: "You reported on your alliance status.",
			Flags:   discordgo.MessageFlagsEphemeral,
		})

		// Notify editors
		cid, err := config.GetEnviroVar("EDITOR_CHAT_CHANNEL_ID")
		if err == nil {
			_, err = s.ChannelMessageSend(cid, fmt.Sprintf("<@%s> confirmed that their alliance (%s) is updated.", uid, ident))
		} else {
			logutil.Printf(logutil.YELLOW, "\nWARN | EDITOR_CHAT_CHANNEL_ID not set. User %s confirmed that their alliance (%s) is updated.\n", uid, ident)
		}
		return
	}

	cmdName, _, _ := strings.Cut(data.CustomID, "_")
	if cmd, exists := slashcommands.Get(cmdName); exists {
		if buttonCmd, ok := cmd.(slashcommands.ButtonHandler); ok {
			if err := buttonCmd.HandleButton(s, i.Interaction, data.CustomID); err != nil {
				log.Println(err)
			}
		}
	}
}

func OnSelectMenuInteractionCreate(s *discordgo.Session, i *discordgo.InteractionCreate) {
	defer func() {
		if err := recover(); err != nil {
			log.Printf("handler OnSelectMenuInteractionCreate recovered from a panic.\n%v\n%s", err, debug.Stack())
			discordutil.ReplyWithPanicError(s, i.Interaction, err)
		}
	}()

	if i.Type != discordgo.InteractionMessageComponent {
		return
	}

	data := i.MessageComponentData()
	if data.ComponentType != discordgo.SelectMenuComponent {
		return
	}

	cmdName, _, _ := strings.Cut(data.CustomID, "_")
	if cmd, exists := slashcommands.Get(cmdName); exists {
		if selectMenuCmd, ok := cmd.(slashcommands.SelectMenuHandler); ok {
			if err := selectMenuCmd.HandleSelectMenu(s, i.Interaction, data.CustomID); err != nil {
				log.Println(err)
			}
		}
	}
}
