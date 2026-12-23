package kms

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/gsoultan/gio/auth"
	"github.com/gsoultan/gio/s3err"
)

const targetPrefix = "TrentService."

// IsRequest reports whether r is an AWS KMS JSON API call.
func IsRequest(r *http.Request) bool {
	return r.Method == http.MethodPost && r.URL.Path == "/" && strings.HasPrefix(r.Header.Get("X-Amz-Target"), targetPrefix)
}

// Handler serves the KMS key management calls gio supports: CreateKey,
// DescribeKey, ListKeys, EnableKey, DisableKey, ScheduleKeyDeletion,
// CancelKeyDeletion, CreateAlias, DeleteAlias and ListAliases. Every
// signed-in account manages its own keys; temporary credentials cannot.
type Handler struct {
	// Verifier checks signatures; its Service must be "kms".
	Verifier *auth.Verifier
	Keys     *Manager
	Logger   *slog.Logger
}

type apiError struct {
	status int
	Type   string `json:"__type"`
	Msg    string `json:"message"`
}

func (e *apiError) Error() string { return e.Type + ": " + e.Msg }

func apiErr(status int, typ, msg string) *apiError { return &apiError{status, typ, msg} }

func (h *Handler) log() *slog.Logger {
	if h.Logger != nil {
		return h.Logger
	}
	return slog.Default()
}

type keyMetadata struct {
	AWSAccountID string   `json:"AWSAccountId"`
	KeyID        string   `json:"KeyId"`
	Arn          string   `json:"Arn"`
	CreationDate float64  `json:"CreationDate"`
	Enabled      bool     `json:"Enabled"`
	Description  string   `json:"Description"`
	KeyUsage     string   `json:"KeyUsage"`
	KeyState     string   `json:"KeyState"`
	DeletionDate *float64 `json:"DeletionDate,omitempty"`
	Origin       string   `json:"Origin"`
	KeyManager   string   `json:"KeyManager"`
	KeySpec      string   `json:"KeySpec"`
	EncAlgs      []string `json:"EncryptionAlgorithms"`
	MultiRegion  bool     `json:"MultiRegion"`
}

func epoch(t time.Time) float64 { return float64(t.UnixMilli()) / 1000 }

func (h *Handler) metadata(k *Key) keyMetadata {
	md := keyMetadata{AWSAccountID: k.Owner, KeyID: k.ID, Arn: k.ARN(h.Keys.region()), CreationDate: epoch(k.Created),
		Enabled: k.State == StateEnabled, Description: k.Description, KeyUsage: "ENCRYPT_DECRYPT", KeyState: k.State,
		Origin: "AWS_KMS", KeyManager: "CUSTOMER", KeySpec: "SYMMETRIC_DEFAULT", EncAlgs: []string{"SYMMETRIC_DEFAULT"}}
	if k.Managed {
		md.KeyManager = "AWS"
	}
	if !k.DeletionDate.IsZero() {
		d := epoch(k.DeletionDate)
		md.DeletionDate = &d
	}
	return md
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
	if err != nil {
		h.writeError(w, apiErr(http.StatusBadRequest, "ValidationException", "cannot read the request body"))
		return
	}
	if r.Header.Get("X-Amz-Content-Sha256") == "" {
		sum := sha256.Sum256(body)
		r.Header.Set("X-Amz-Content-Sha256", hex.EncodeToString(sum[:]))
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	res, err := h.Verifier.Verify(r)
	if err != nil {
		var se *s3err.Error
		if errors.As(err, &se) {
			code := se.Code
			if code == "InvalidAccessKeyId" {
				code = "UnrecognizedClientException"
			}
			h.writeError(w, apiErr(se.Status, code, se.Message))
			return
		}
		h.writeError(w, err)
		return
	}
	if res.Anonymous || res.Creds.Session != nil {
		h.writeError(w, apiErr(http.StatusBadRequest, "AccessDeniedException", "KMS keys are managed with long-term access keys"))
		return
	}
	owner := res.Creds.Owner
	var in struct {
		KeyID               string `json:"KeyId"`
		Description         string `json:"Description"`
		PendingWindowInDays int    `json:"PendingWindowInDays"`
		AliasName           string `json:"AliasName"`
		TargetKeyID         string `json:"TargetKeyId"`
		KeySpec             string `json:"KeySpec"`
		KeyUsage            string `json:"KeyUsage"`
	}
	if len(body) > 0 {
		if err := json.Unmarshal(body, &in); err != nil {
			h.writeError(w, apiErr(http.StatusBadRequest, "SerializationException", "the request body is not valid JSON"))
			return
		}
	}
	var out any
	op := strings.TrimPrefix(r.Header.Get("X-Amz-Target"), targetPrefix)
	switch op {
	case "CreateKey":
		if (in.KeySpec != "" && in.KeySpec != "SYMMETRIC_DEFAULT") || (in.KeyUsage != "" && in.KeyUsage != "ENCRYPT_DECRYPT") {
			err = apiErr(http.StatusBadRequest, "UnsupportedOperationException", "gio supports SYMMETRIC_DEFAULT ENCRYPT_DECRYPT keys only")
			break
		}
		var k *Key
		if k, err = h.Keys.CreateKey(owner, in.Description); err == nil {
			h.log().Info("kms: key created", "owner", owner, "key", k.ID)
			out = map[string]any{"KeyMetadata": h.metadata(k)}
		}
	case "DescribeKey":
		var k *Key
		if k, err = h.Keys.Describe(owner, in.KeyID); errors.Is(err, ErrNotFound) && in.KeyID == DefaultAlias {
			k, err = h.Keys.ForUse(owner, DefaultAlias)
		}
		if k != nil && err == nil {
			out = map[string]any{"KeyMetadata": h.metadata(k)}
		}
	case "ListKeys":
		var keys []*Key
		if keys, err = h.Keys.List(owner); err == nil {
			list := []map[string]string{}
			for _, k := range keys {
				list = append(list, map[string]string{"KeyId": k.ID, "KeyArn": k.ARN(h.Keys.region())})
			}
			out = map[string]any{"Keys": list, "Truncated": false}
		}
	case "EnableKey", "DisableKey", "CancelKeyDeletion":
		state := StateEnabled
		if op != "EnableKey" {
			state = StateDisabled
		}
		var k *Key
		if k, err = h.Keys.SetState(owner, in.KeyID, state, 0); err == nil {
			h.log().Info("kms: key state changed", "owner", owner, "key", k.ID, "state", state)
			if op == "CancelKeyDeletion" {
				out = map[string]any{"KeyId": k.ARN(h.Keys.region())}
			} else {
				out = map[string]any{}
			}
		}
	case "ScheduleKeyDeletion":
		days := in.PendingWindowInDays
		if days == 0 {
			days = 30
		}
		var k *Key
		if k, err = h.Keys.SetState(owner, in.KeyID, StatePendingDeletion, days); err == nil {
			h.log().Warn("kms: key scheduled for deletion", "owner", owner, "key", k.ID, "date", k.DeletionDate)
			out = map[string]any{"KeyId": k.ARN(h.Keys.region()), "DeletionDate": epoch(k.DeletionDate),
				"KeyState": k.State, "PendingWindowInDays": days}
		}
	case "CreateAlias":
		if err = h.Keys.CreateAlias(owner, in.AliasName, in.TargetKeyID); err == nil {
			out = map[string]any{}
		}
	case "DeleteAlias":
		if err = h.Keys.DeleteAlias(owner, in.AliasName); err == nil {
			out = map[string]any{}
		}
	case "ListAliases":
		var al map[string]string
		if al, err = h.Keys.Aliases(owner); err == nil {
			list := []map[string]string{}
			for name, id := range al {
				if in.KeyID != "" && in.KeyID != id {
					continue
				}
				list = append(list, map[string]string{"AliasName": name, "AliasArn": "arn:aws:kms:" + h.Keys.region() + ":" + owner + ":" + name, "TargetKeyId": id})
			}
			out = map[string]any{"Aliases": list, "Truncated": false}
		}
	default:
		err = apiErr(http.StatusBadRequest, "UnsupportedOperationException", "gio does not support KMS "+op)
	}
	if err != nil {
		h.writeError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/x-amz-json-1.1")
	json.NewEncoder(w).Encode(out)
}

func (h *Handler) writeError(w http.ResponseWriter, err error) {
	var e *apiError
	switch {
	case errors.As(err, &e):
	case errors.Is(err, ErrNotFound):
		e = apiErr(http.StatusBadRequest, "NotFoundException", "Key not found")
	case errors.Is(err, ErrPending), errors.Is(err, ErrDisabled):
		e = apiErr(http.StatusBadRequest, "KMSInvalidStateException", err.Error())
	default:
		if strings.HasPrefix(err.Error(), "kms: ") {
			e = apiErr(http.StatusBadRequest, "ValidationException", strings.TrimPrefix(err.Error(), "kms: "))
		} else {
			h.log().Error("kms request failed", "err", err)
			e = apiErr(http.StatusInternalServerError, "KMSInternalException", "internal error")
		}
	}
	w.Header().Set("Content-Type", "application/x-amz-json-1.1")
	w.WriteHeader(e.status)
	json.NewEncoder(w).Encode(e)
}
