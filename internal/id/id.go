// Package id implements Chatz's case-sensitive, AuthProxy-style resource IDs.
// IDs are public identifiers. Generate session and invitation secrets separately.
package id

import (
	"crypto/rand"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
)

// Prefix identifies a resource kind, including the trailing underscore.
type Prefix string

const (
	PrefixUser             Prefix = "usr_"
	PrefixIdentity         Prefix = "idn_"
	PrefixInvitation       Prefix = "inv_"
	PrefixLoginTransaction Prefix = "lgn_"
	PrefixSession          Prefix = "sess_"
	PrefixConversation     Prefix = "cnv_"
	PrefixBranch           Prefix = "brn_"
	PrefixMessage          Prefix = "msg_"
	PrefixResponse         Prefix = "rsp_"
	PrefixTask             Prefix = "tsk_"
	PrefixTurn             Prefix = "trn_"
	PrefixStep             Prefix = "stp_"
	PrefixAttempt          Prefix = "att_"
	PrefixCommand          Prefix = "cmd_"
	PrefixEvent            Prefix = "evt_"
	PrefixSchedule         Prefix = "sch_"
	PrefixHumanRequest     Prefix = "hri_"
	PrefixDecision         Prefix = "dec_"
	PrefixObject           Prefix = "obj_"
)

func (p Prefix) registered() bool {
	switch p {
	case PrefixUser, PrefixIdentity, PrefixInvitation, PrefixLoginTransaction, PrefixSession,
		PrefixConversation, PrefixBranch, PrefixMessage, PrefixResponse,
		PrefixTask, PrefixTurn, PrefixStep, PrefixAttempt, PrefixCommand, PrefixEvent,
		PrefixSchedule, PrefixHumanRequest, PrefixDecision, PrefixObject:
		return true
	}
	return false
}

const (
	alphabet  = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
	suffixLen = 16
)

// ID is a resource ID. The zero value represents an absent optional reference.
type ID string

const Nil ID = ""

// New generates an ID for a registered prefix. An unknown prefix is a
// programming error. Call New outside deterministic workflow code.
func New(prefix Prefix) ID {
	if !prefix.registered() {
		panic("id: unregistered resource prefix")
	}
	var suffix [suffixLen]byte
	limit := big.NewInt(int64(len(alphabet)))
	for i := range suffix {
		n, err := rand.Int(rand.Reader, limit)
		if err != nil {
			panic(err)
		}
		suffix[i] = alphabet[n.Int64()]
	}
	return ID(string(prefix) + string(suffix[:]))
}

func (id ID) String() string { return string(id) }
func (id ID) IsNil() bool    { return id == Nil }

// Parse validates the complete ID. Use ValidatePrefix to require a specific kind.
func Parse(s string) (ID, error) {
	if len(s) <= suffixLen {
		return Nil, errors.New("id: missing prefix or incomplete suffix")
	}
	split := len(s) - suffixLen
	if !Prefix(s[:split]).registered() {
		return Nil, errors.New("id: invalid prefix or suffix length")
	}
	for i := split; i < len(s); i++ {
		if strings.IndexByte(alphabet, s[i]) < 0 {
			return Nil, errors.New("id: invalid base62 suffix")
		}
	}
	return ID(s), nil
}

// ValidatePrefix checks a required ID, including IDs constructed by a type cast.
func (id ID) ValidatePrefix(expected Prefix) error {
	if _, err := Parse(string(id)); err != nil {
		return err
	}
	if actual := Prefix(id[:len(id)-suffixLen]); actual != expected {
		return fmt.Errorf("id: expected prefix %q, got %q", expected, actual)
	}
	return nil
}

// MarshalText preserves case when encoding IDs as JSON strings.
func (id ID) MarshalText() ([]byte, error) {
	if _, err := Parse(string(id)); err != nil {
		return nil, err
	}
	return []byte(id), nil
}

// UnmarshalText validates IDs decoded from text, including JSON object keys.
func (id *ID) UnmarshalText(text []byte) error {
	return id.set(string(text))
}

// UnmarshalJSON rejects malformed IDs. Use a pointer for nullable JSON fields.
func (id *ID) UnmarshalJSON(data []byte) error {
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}
	return id.set(s)
}

// Scan reads a PostgreSQL text value or a nullable reference.
func (id *ID) Scan(src any) error {
	switch v := src.(type) {
	case nil:
		*id = Nil
		return nil
	case string:
		return id.set(v)
	case []byte:
		return id.UnmarshalText(v)
	default:
		return fmt.Errorf("id: cannot scan %T", src)
	}
}

func (id *ID) set(s string) error {
	parsed, err := Parse(s)
	if err != nil {
		return err
	}
	*id = parsed
	return nil
}

// Value writes the ID as text, mapping an absent optional reference to NULL.
func (id ID) Value() (driver.Value, error) {
	if id.IsNil() {
		return nil, nil
	}
	if _, err := Parse(string(id)); err != nil {
		return nil, err
	}
	return string(id), nil
}
