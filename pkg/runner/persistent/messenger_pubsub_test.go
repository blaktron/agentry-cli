package persistent

import (
	"strings"
	"testing"

	"github.com/blaktron/agentry-cli/runnerimage/messenger"
)

// TestGoogleChatPubSubConsentNamesThePath: the sentence says Google alone
// carries the messages, names the three hosts the role reaches, and says no
// relay of Agentry's is on the path.
func TestGoogleChatPubSubConsentNamesThePath(t *testing.T) {
	k, _ := messenger.Lookup(messenger.KindGoogleChatPubSub)
	line := messengerLine(k, MessengerAccount{Kind: k.Name, Name: "chat-app@x.iam.gserviceaccount.com"})
	for _, want := range []string{"Google carries them", "no server of SecureAgentry's is on the path", "pubsub.googleapis.com, chat.googleapis.com, oauth2.googleapis.com", "the agent is never given it"} {
		if !strings.Contains(line, want) {
			t.Errorf("the sentence lacks %q:\n%s", want, line)
		}
	}
}
