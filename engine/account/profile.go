package account

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"

	"github.com/windshare/windshare/core/diagnostics"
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

// Both fields can be unresolved. A profile read covers them together without
// retaining a draft, the submitted code or the original request.
type ProfileReview struct {
	Nickname bool `json:"nickname,omitempty"`
	Email    bool `json:"email,omitempty"`
}

type profileWorkflow struct {
	review ProfileReview
	// Only the display may use a newer acknowledged revision after a failed
	// cache write. It cannot replace the stored device or authorize a share.
	confirmed Profile
}

func (p profileWorkflow) visible(stored Profile) Profile {
	if p.confirmed.Revision > stored.Revision {
		return p.confirmed
	}
	return stored
}

func (p *profileWorkflow) reconcile(previous, current Record) {
	if p.review == (ProfileReview{}) && p.confirmed.Revision == 0 {
		return
	}
	before := p.visible(previous.Profile)
	if current.Profile.Revision >= p.confirmed.Revision {
		p.confirmed = Profile{}
	}
	after := p.visible(current.Profile)
	if before.Nickname != after.Nickname {
		p.review.Nickname = false
	}
	if before.Email != after.Email || previous.PendingEmail.Challenge.ID != current.PendingEmail.Challenge.ID {
		p.review.Email = false
	}
}

type PendingEmail struct {
	Address   string    `json:"address"`
	Challenge Challenge `json:"challenge"`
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
	return service.editAccount(ctx, accountID, CommandRefreshProfile, func(ctx context.Context, record Record) error {
		if base64.RawURLEncoding.EncodeToString(record.Credential.ID[:]) != credentialID {
			return ErrSuperseded
		}
		if err := service.requestTicket(ctx, record); err != nil {
			return err
		}
		service.mu.Lock()
		defer service.mu.Unlock()
		if record.sameDevice(service.record) && service.workflow.profile.review != (ProfileReview{}) {
			service.setProfileReviewLocked(ctx, ProfileReview{})
		}
		return nil
	})
}

func (service *Service) SetNickname(ctx context.Context, accountID, nickname string) error {
	return service.editAccount(ctx, accountID, CommandNickname, func(ctx context.Context, record Record) error {
		return service.submitProfile(ctx, record, "/v1/accounts/profile/nickname", nicknameEdit{nickname})
	})
}

func (service *Service) RequestProfileEmail(ctx context.Context, accountID, address string) error {
	return service.editAccount(ctx, accountID, CommandRequestProfileEmail, func(ctx context.Context, record Record) error {
		if err := service.prepareDelivery(ctx, record, replaceDelivery); err != nil {
			return err
		}
		var pending PendingEmail
		err := service.submitDeviceChange(ctx, record, "/v1/accounts/profile/email", struct {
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
	return service.editAccount(ctx, accountID, CommandConfirmProfileEmail, func(ctx context.Context, record Record) error {
		pending := record.PendingEmail
		if !pending.Challenge.IsDelivery() || challengeID == "" {
			return errEmailCodeRejected
		}
		if challengeID != pending.Challenge.ID {
			// A live replacement can still be used. Requesting another email would retire it.
			if pending.Challenge.HasEmailCode(service.config.Now()) {
				return errSetupChanged
			}
			return errEmailCodeRejected
		}
		if err := service.prepareDelivery(ctx, record, verifyDelivery); err != nil {
			return err
		}
		err := service.submitProfile(ctx, record, "/v1/accounts/profile/email/verify", emailEdit{pending.Address, challengeID, code})
		if remoteOutcome(err) == Confirmed {
			// The mailbox changed remotely even if its new profile could not be saved.
			service.retainVerification(ctx, record, retireVerification(record))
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

func (service *Service) setProfileReviewLocked(ctx context.Context, review ProfileReview) {
	service.workflow.profile.review = review
	if service.config.Diagnostics.Enabled() {
		fields := diagnostics.Fields{"nickname": diagnostics.Bool(review.Nickname), "email": diagnostics.Bool(review.Email)}
		credentialFields(fields, service.record.Credential)
		service.emitCommandEvent(ctx, "account_profile_review_changed", fields)
	}
	service.notifyLocked()
}

func (service *Service) rememberProfileResult(ctx context.Context, record Record, input profileEdit, profile Profile, err error) {
	outcome := remoteOutcome(err)
	unsaved := outcome == Confirmed && !writeApplied(err) && DescribeFailure(err).Code == FailureStorage
	if outcome != Unconfirmed && !unsaved {
		return
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	if !record.sameDevice(service.record) {
		return
	}
	p := &service.workflow.profile
	if unsaved && profile.Revision > p.visible(service.record.Profile).Revision {
		p.confirmed = profile
	}
	review := p.review
	switch edit := input.(type) {
	case nicknameEdit:
		review.Nickname = outcome == Unconfirmed
	case emailEdit:
		if edit.Challenge == service.record.PendingEmail.Challenge.ID {
			review.Email = outcome == Unconfirmed
		}
	}
	if review != p.review {
		service.setProfileReviewLocked(ctx, review)
	} else if unsaved {
		service.notifyLocked()
	}
}

func (service *Service) submitProfile(ctx context.Context, record Record, path string, input profileEdit) (result error) {
	var profile Profile
	defer func() {
		if result != nil {
			service.rememberProfileResult(ctx, record, input, profile, result)
		}
	}()
	err := service.submitDeviceChange(ctx, record, path, input, &profile, RequestTimeout)
	if err == nil && (profile.Revision == 0 || !input.matches(profile)) {
		err = Unconfirmed.failure(serviceauthority.ErrFormat)
	}
	if err != nil {
		if canCheckOutcome(ctx, err) {
			profile, err = service.checkProfile(ctx, record, input, err)
			return err
		}
		remote, ok := errors.AsType[*fault](err)
		if !ok || remote.Kind != "nickname_cooldown" || remote.Profile.Revision == 0 {
			return err
		}
		// Another device already changed the nickname. Publish its name and deadline with the refusal.
		profile = remote.Profile
	}
	if saveErr := service.saveConfirmedProfile(ctx, record, profile); saveErr != nil {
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
func (service *Service) checkProfile(ctx context.Context, previous Record, edit profileEdit, original error) (Profile, error) {
	var reply session
	var err error
	if service.needsTicket(previous) {
		reply, err = service.lookupForRenewal(ctx, previous)
	} else {
		reply, err = service.lookupTicket(ctx, previous, outcomeCheckTimeout)
	}
	matches := err == nil && reply.Profile.Revision > 0 && reply.Profile.Revision >= previous.Profile.Revision && edit.matches(reply.Profile)
	// A signed ticket may restore a blocked account even if the edit is still
	// pending. Keep a usable cache intact on an inconclusive profile read.
	if err != nil || matches || !service.validTicket(previous) {
		err = service.finishIssuance(ctx, previous, reply, err)
	}
	confirmed := matches && (err == nil || remoteOutcome(err) == Confirmed)
	service.emitOutcomeCheck(ctx, "account_profile_check_completed", original, confirmed, err)
	if !confirmed {
		return Profile{}, original
	}
	return reply.Profile, err
}

// A confirmed profile revision belongs to the account. Device-specific
// recovery evidence stays in rememberProfileResult and never crosses logins.
func (service *Service) saveConfirmedProfile(ctx context.Context, previous Record, profile Profile) error {
	if err := service.lockLocal(ctx); err != nil {
		return err
	}
	defer func() { <-service.local }()
	record, err := service.updateRecord(ctx, profileChange, func(current Record) (Record, error) {
		if !current.sameAccount(previous) {
			return Record{}, ErrSuperseded
		}
		current = service.withVerification(current)
		if profile.Revision >= current.Profile.Revision {
			current.Profile = profile
		} else if profile.Email != "" && profile.Email == previous.PendingEmail.Address && current.PendingEmail == previous.PendingEmail {
			// A later mailbox change can overtake the reply that consumed this
			// delivery. Retire only that delivery without rolling back the profile.
			return retireVerification(current).apply(current), nil
		}
		current.retireConfirmedEmail()
		return current, nil
	})
	if err != nil && !writeApplied(err) {
		return err
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	service.adoptLocked(record)
	service.notifyLocked()
	return err
}
