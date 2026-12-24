package id_test

import (
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/rmorlok/chatz/internal/id"
	"github.com/stretchr/testify/require"
)

const conversation = "cnv_7Ks9mPqR2xvN3bXY"

func TestResourceKinds(t *testing.T) {
	prefixes := map[id.Prefix]string{
		id.PrefixUser: "usr_", id.PrefixIdentity: "idn_", id.PrefixInvitation: "inv_",
		id.PrefixLoginTransaction: "lgn_", id.PrefixSession: "sess_",
		id.PrefixConversation: "cnv_", id.PrefixBranch: "brn_", id.PrefixMessage: "msg_",
		id.PrefixResponse: "rsp_", id.PrefixTask: "tsk_", id.PrefixTurn: "trn_",
		id.PrefixStep: "stp_", id.PrefixAttempt: "att_", id.PrefixCommand: "cmd_",
		id.PrefixEvent: "evt_", id.PrefixSchedule: "sch_", id.PrefixHumanRequest: "hri_",
		id.PrefixDecision: "dec_", id.PrefixObject: "obj_",
	}
	for prefix, literal := range prefixes {
		t.Run(literal, func(t *testing.T) {
			value := id.New(prefix)
			require.Regexp(t, "^"+literal+"[0-9A-Za-z]{16}$", value.String())
			require.NotEqual(t, value, id.New(prefix))
			parsed, err := id.Parse(value.String())
			require.NoError(t, err)
			require.Equal(t, value, parsed)
			require.NoError(t, parsed.ValidatePrefix(prefix))
		})
	}
	require.Panics(t, func() { id.New("tok_") })
}

func TestRoundTrip(t *testing.T) {
	original, err := id.Parse(conversation)
	require.NoError(t, err)
	require.Equal(t, conversation, url.PathEscape(original.String()))
	require.NotEqual(t, original, id.ID(strings.ToLower(conversation)))
	require.Error(t, original.ValidatePrefix(id.PrefixMessage))
	require.Error(t, original.ValidatePrefix("cn"))

	data, err := json.Marshal(original)
	require.NoError(t, err)
	require.Equal(t, `"`+conversation+`"`, string(data))
	var decoded id.ID
	require.NoError(t, json.Unmarshal(data, &decoded))
	require.Equal(t, original, decoded)
	var byID map[id.ID]int
	require.NoError(t, json.Unmarshal([]byte(`{"`+conversation+`":1}`), &byID))
	require.Equal(t, 1, byID[original])
	require.Error(t, json.Unmarshal([]byte(`{"bad":2}`), &byID))

	var valuer driver.Valuer = original
	stored, err := valuer.Value()
	require.NoError(t, err)
	require.Equal(t, conversation, stored)
	var scanned id.ID
	var scanner sql.Scanner = &scanned
	require.NoError(t, scanner.Scan(stored))
	require.Equal(t, original, scanned)
	source := []byte(conversation)
	require.NoError(t, scanner.Scan(source))
	source[4] = 'a'
	require.Equal(t, original, scanned)
}

func TestOptionalReferences(t *testing.T) {
	value := id.ID(conversation)
	require.NoError(t, value.Scan(nil))
	require.True(t, value.IsNil())
	require.Error(t, value.ValidatePrefix(id.PrefixConversation))
	stored, err := value.Value()
	require.NoError(t, err)
	require.Nil(t, stored)
	for _, input := range []string{"null", `""`, "42"} {
		require.Error(t, json.Unmarshal([]byte(input), &value))
	}
	var optional *id.ID
	require.NoError(t, json.Unmarshal([]byte("null"), &optional))
	require.Nil(t, optional)
}

func TestInvalidInput(t *testing.T) {
	value := id.ID(conversation)
	require.Error(t, value.Scan(42))
	for _, input := range []string{
		"", "cnv_", "0123456789abcdef", "tok_0123456789abcdef", "CNV_0123456789abcdef",
		conversation[:len(conversation)-1], conversation + "0", "cnv0123456789abcdef",
		"cnv_0123456789abcde_", "cnv_0123456789abcde/", "cnv_0123456789abcdé",
		"cnv_0123456789abcde\n", "cnv_0123456789abcde ",
	} {
		t.Run(input, func(t *testing.T) {
			parsed, err := id.Parse(input)
			require.Error(t, err)
			require.Equal(t, id.Nil, parsed)
			require.Error(t, id.ID(input).ValidatePrefix(id.PrefixConversation))
			require.Error(t, value.Scan(input))
			require.Error(t, value.Scan([]byte(input)))
			data, err := json.Marshal(input)
			require.NoError(t, err)
			require.Error(t, json.Unmarshal(data, &value))
			require.Equal(t, id.ID(conversation), value, "invalid input overwrote a valid ID")
			_, err = json.Marshal(id.ID(input))
			require.Error(t, err)
			if input != "" {
				_, err = id.ID(input).Value()
				require.Error(t, err)
			}
		})
	}
}

func FuzzConversationID(f *testing.F) {
	for _, s := range []string{conversation, "", "msg_0123456789abcdef", "cnv_0123456789abcd\xff0"} {
		f.Add(s)
	}
	want := regexp.MustCompile("^[0-9A-Za-z]{16}$")
	f.Fuzz(func(t *testing.T, s string) {
		suffix, ok := strings.CutPrefix(s, "cnv_")
		valid := id.ID(s).ValidatePrefix(id.PrefixConversation) == nil
		if valid != (ok && want.MatchString(suffix)) {
			t.Fatalf("incorrect classification for %q", s)
		}
	})
}
