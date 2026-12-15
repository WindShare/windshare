package account

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"

	"github.com/windshare/windshare/core/serviceauthority"
)

type Nickname struct {
	Value        string `json:"value"`
	NextChangeAt int64  `json:"next_change_at"`
}

type Profile struct {
	Revision uint64   `json:"revision"`
	Nickname Nickname `json:"nickname,omitzero"`
	Email    string   `json:"email,omitempty"`
}

type PendingEmail struct {
	Address   string    `json:"address"`
	Challenge Challenge `json:"challenge"`
}

func (record *Record) sameAccount(other Record) bool {
	return record.Credential != nil && other.Credential != nil && record.Credential.Account == other.Credential.Account
}

func (record *Record) advanceAccountState(previous Record) {
	if record.sameAccount(previous) {
		record.Entitlement = serviceauthority.Advance(previous.Entitlement, record.Entitlement)
		if previous.Profile.Revision > record.Profile.Revision {
			record.Profile = previous.Profile
		}
	}
}

func (record *Record) mergeIssuance(current Record) {
	// A ticket refresh can race a profile write from another process. The authority
	// versions confirmed changes; the pending delivery belongs to the local workflow.
	record.advanceAccountState(current)
	if record.sameAccount(current) {
		record.PendingEmail = current.PendingEmail
		record.RetiredDeliveryRevision = current.RetiredDeliveryRevision
		record.retireConfirmedEmail()
	}
}

func (record *Record) retireConfirmedEmail() {
	if pending := record.PendingEmail; pending.Address != "" && pending.Address == record.Profile.Email {
		record.RetiredDeliveryRevision = max(record.RetiredDeliveryRevision, pending.Challenge.DeliveryRevision)
		record.PendingEmail = PendingEmail{}
	}
}

// RefreshProfile is a read for one unresolved edit. A general RefreshOnce can
// start setup when another process has removed the selection in the meantime.
func (service *Service) RefreshProfile(ctx context.Context, accountID, credentialID string) error {
	return service.editAccount(ctx, accountID, CommandRefreshProfile, func(record Record) error {
		if base64.RawURLEncoding.EncodeToString(record.Credential.ID[:]) != credentialID {
			return ErrSuperseded
		}
		return service.requestTicket(ctx, record)
	})
}

func (service *Service) SetNickname(ctx context.Context, accountID, nickname string) error {
	return service.editAccount(ctx, accountID, CommandNickname, func(record Record) error {
		return service.submitProfile(ctx, record, "/v1/accounts/profile/nickname", nicknameEdit{nickname})
	})
}

func (service *Service) RequestProfileEmail(ctx context.Context, accountID, address string) error {
	return service.editAccount(ctx, accountID, CommandRequestProfileEmail, func(record Record) error {
		var pending PendingEmail
		err := service.callWithTimeout(ctx, "/v1/accounts/profile/email", record.Credential.Secret, struct {
			Email string `json:"email"`
		}{address}, &pending, EmailRequestTimeout)
		if err != nil {
			return err
		}
		if pending.Address == "" {
			return Unconfirmed.failure(errInvalidRegistrationChallenge)
		}
		return service.saveDelivery(ctx, record, verification{pending: pending})
	})
}

func (service *Service) ConfirmProfileEmail(ctx context.Context, accountID, challengeID, code string) error {
	return service.editAccount(ctx, accountID, CommandConfirmProfileEmail, func(record Record) error {
		pending := record.PendingEmail
		if !pending.Challenge.IsDelivery() || challengeID != pending.Challenge.ID {
			return errEmailCodeRejected
		}
		if err := service.prepareVerification(ctx, record, pending.Challenge); err != nil {
			return err
		}
		err := service.submitProfile(ctx, record, "/v1/accounts/profile/email/verify", emailEdit{pending.Address, challengeID, code})
		if remoteOutcome(err) == Confirmed {
			// The mailbox changed remotely even if its new profile could not be saved.
			service.retainVerification(record, retireVerification(record))
			return err
		}
		remote, ok := errors.AsType[*fault](err)
		if !ok {
			return err
		}
		switch remote.code() {
		case FailureEmailCodeIncorrect:
			if pending.Challenge.HasEmailCode(service.config.Now()) {
				return err
			}
			err = Rejected.failure(errEmailCodeRejected)
		case FailureEmailCodeRejected, FailureEmailTaken:
			// The authority has either retired this challenge or consumed it
			// before checking whether the mailbox was already taken.
		default:
			return err
		}
		return errors.Join(err, service.saveVerification(ctx, record, retireVerification(record)))
	})
}

type nicknameEdit struct {
	Nickname string `json:"nickname"`
}

func (edit nicknameEdit) matches(profile Profile) bool {
	return profile.Nickname.Value != "" && profile.Nickname.Value == strings.TrimSpace(edit.Nickname)
}

type emailEdit struct {
	Email     string `json:"email"`
	Challenge string `json:"challenge"`
	Code      string `json:"code"`
}

func (edit emailEdit) matches(profile Profile) bool {
	return profile.Email != "" && profile.Email == edit.Email
}

type profileEdit interface {
	matches(Profile) bool
}

func (service *Service) submitProfile(ctx context.Context, record Record, path string, input profileEdit) error {
	var profile Profile
	err := service.call(ctx, path, record.Credential.Secret, input, &profile)
	if err == nil && (profile.Revision == 0 || !input.matches(profile)) {
		err = Unconfirmed.failure(serviceauthority.ErrFormat)
	}
	if err != nil {
		if canCheckOutcome(ctx, err) {
			return service.checkProfile(ctx, record, input, err)
		}
		remote, ok := errors.AsType[*fault](err)
		if !ok || remote.Kind != "nickname_cooldown" || remote.Profile.Revision == 0 {
			return err
		}
		// Another device already changed the nickname. Publish its name and deadline with the refusal.
		profile = remote.Profile
	}
	if saveErr := service.saveProfileEdit(ctx, record, func(current *Record) {
		if profile.Revision >= current.Profile.Revision {
			current.Profile = profile
		}
		current.retireConfirmedEmail()
	}); saveErr != nil {
		if err != nil {
			return errors.Join(err, saveErr)
		}
		return Confirmed.failure(saveErr)
	}
	return err
}

// The ticket endpoint reads the signed-in account without replaying the edit.
// Only an authenticated reply for the original credential can settle a lost
// response. A different value may just mean the first request is still pending.
func (service *Service) checkProfile(ctx context.Context, previous Record, edit profileEdit, original error) error {
	renew := service.needsTicket(previous)
	var reply session
	var err error
	if renew {
		reply, err = service.lookupForRenewal(ctx, previous)
	} else {
		reply, err = service.lookupTicket(ctx, previous, outcomeCheckTimeout)
	}
	matches := err == nil && reply.Profile.Revision > 0 && reply.Profile.Revision >= previous.Profile.Revision && edit.matches(reply.Profile)
	// A verified ticket can satisfy a share even when the profile is still old.
	if err != nil || matches || renew {
		// An explicit denial applies to the credential even if an unrelated
		// profile edit is still unresolved and its cached ticket has time left.
		err = service.finishIssuance(ctx, previous, reply, err)
	}
	confirmed := matches && (err == nil || remoteOutcome(err) == Confirmed)
	service.emitOutcomeCheck("account_profile_check_completed", previous, confirmed, err)
	if !confirmed {
		return original
	}
	return err
}

func (service *Service) saveProfileEdit(ctx context.Context, previous Record, apply func(*Record)) error {
	if err := service.lockLocal(ctx); err != nil {
		return err
	}
	defer func() { <-service.local }()
	record, err := service.updateRecord(ctx, func(current Record) (Record, error) {
		if !sameIdentity(current, previous) {
			return Record{}, ErrSuperseded
		}
		// A successful write can also commit a delivered challenge that was
		// previously held only in this process.
		service.mu.Lock()
		current, _ = service.withVerificationLocked(current)
		service.mu.Unlock()
		apply(&current)
		return current, nil
	})
	if err != nil {
		return err
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	service.adoptLocked(record)
	service.notifyLocked()
	return nil
}
