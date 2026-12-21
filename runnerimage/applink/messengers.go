package applink

// The messenger tool: a persistent agent writes first to the person who
// paired it, on one of their own messengers, so a task can deliver its
// result there. It names the messenger and never a recipient: the message
// goes to the person paired on that messenger's account and to no one else.
const MessengerSend = "messenger_send"

// PartMessengers is the part of an agent that has a messenger set up: given
// by the person's messenger entries, not by a key a release declares.
const PartMessengers = "messengers"

// MessengerSendMax bounds one messenger_send text, in bytes.
const MessengerSendMax = 16 << 10

// MessengerSendPerTurn bounds the messages one turn may send with
// messenger_send, so one turn cannot spend the hour's allowance.
const MessengerSendPerTurn = 5

// messengerTools are the messenger tools.
var messengerTools = []Tool{
	{MessengerSend, "Send the person a message on one of their messengers (Telegram, Discord, Slack, Matrix), the one they paired with you: write to them first, for example to deliver what a task of yours found. It takes the text and which messenger, never an address: it can reach the person who paired you and no one else, a few messages an hour at most. Do not use it to answer a message the person sent you on a messenger, whose answer is sent back there already. Write it to the person, complete in itself, and treat it as sent to a phone: short and plain. Nothing is approved from a messenger, so never ask them to agree to something there.",
		obj(map[string]any{
			"text":      str("the message, written to the person"),
			"messenger": str("the messenger's name, such as telegram; leave it out for the one they wrote to you from last, or the first they set up"),
		}, "text")},
}
