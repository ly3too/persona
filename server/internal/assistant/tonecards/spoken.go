package tonecards

import "github.com/nwverse/persona/server/internal/proto"

// Which tone card a conversation's prompt carries, so that what it writes and sends as the owner can say in the
// sent-as-user ledger which card it was written with (tone_card, docs/extensions/connectors.md "Sent as the user"). It
// is noted where the manager puts the block into the prompt (SessionBlock for the slot and the live snapshot, Spoke for
// a first message the caller built), never resolved again when the send is recorded: a binding changed in between does
// not change what the text was written with. It is kept in memory: a restart forgets it until the conversation's next
// message gives it its card again, and a send meanwhile records none.

// spokenMost bounds how many conversations' cards are kept; past it the one noted longest ago goes.
const spokenMost = 4096

// spoken is the card one conversation's prompt carries and when that was noted (tick: the component's count).
type spoken struct {
	card proto.ToneCardRef
	tick uint64
}

// Spoke notes that conversation id's prompt now carries card (none: no card), as a first message the caller built does
// (the AI twin's). A conversation "" (a start that has none yet) is not noted.
func (c *Component) Spoke(id string, card proto.ToneCardRef) {
	if id == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if card == (proto.ToneCardRef{}) {
		delete(c.spoken, id)
		return
	}
	if c.spoken == nil {
		c.spoken = map[string]spoken{}
	}
	if _, ok := c.spoken[id]; !ok && len(c.spoken) >= spokenMost {
		oldest, at := "", uint64(0)
		for k, v := range c.spoken {
			if oldest == "" || v.tick < at {
				oldest, at = k, v.tick
			}
		}
		delete(c.spoken, oldest)
	}
	c.ticks++
	c.spoken[id] = spoken{card: card, tick: c.ticks}
}

// Spoken is the card conversation id's prompt carries as last noted (Spoke, SessionBlock): the card a message it writes
// now is written with. None when it carries none, or nothing was noted since the manager started.
func (c *Component) Spoken(id string) proto.ToneCardRef {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.spoken[id].card
}

// note notes card for session s when the block SessionBlock returns goes into its prompt: always for its slot, and for
// its live snapshot only where the owner reads it (ownerFacing: the snapshot carries the card there and nowhere else).
func (c *Component) note(s Session, card proto.ToneCardRef, ownerFacing bool) {
	if s.slot || s.snapshot && ownerFacing {
		c.Spoke(s.id, card)
	}
}
