package outcomes

import "testing"

func TestOutcomeIdentityUsesResolvedAssistantMessageID(t *testing.T) {
	params := CreateOutcomeParams{
		SessionID: "sess-1",
		RawText:   "Alex agreed to review.",
		People:    []string{"Alex"},
		Topics:    []string{"API"},
	}
	key1, hash1 := outcomeIdentity("user-1", "msg-turn-1", params)
	key2, hash2 := outcomeIdentity("user-1", "msg-turn-2", params)
	if key1 == key2 || hash1 == hash2 {
		t.Fatalf("distinct resolved assistant turns collided: %s == %s", key1, key2)
	}

	key1Again, hash1Again := outcomeIdentity("user-1", "msg-turn-1", params)
	if key1 != key1Again || hash1 != hash1Again {
		t.Fatalf("identical resolved turn was not deterministic: %s != %s", key1, key1Again)
	}
}
