// Package pickup manages verified, memory-only tickets for one selected device.
// Callers serialize access, including refreshes, independently of relay issuance.
package pickup

import (
	"time"

	"github.com/windshare/windshare/core/serviceauthority"
)

type Response struct {
	Certificate string `json:"certificate"`
	Ticket      string `json:"ticket"`
}

type Cache struct {
	root                [32]byte
	account, credential [16]byte
	generation          serviceauthority.Generation
	certificate         string
	bearer              string
	expires             time.Time
}

func New(root [32]byte, account, credential [16]byte) Cache {
	return Cache{root: root, account: account, credential: credential}
}

func (c *Cache) Generation() uint64 { return c.generation.Number }

// A mismatch is only a reason to discard the exact presentation. The peer
// cannot lower or advance the signing generation via a rejection.
func (c *Cache) Reject(bearer string) {
	if c.bearer == bearer {
		c.bearer = ""
	}
}

func (c *Cache) Current(now time.Time, selectedCertificate string) string {
	if !now.Before(c.expires) || c.bearer == "" || c.check(selectedCertificate, c.generation) != nil {
		return ""
	}
	return c.bearer
}

func (c *Cache) check(selected string, next serviceauthority.Generation) error {
	if selected == "" || selected == c.certificate {
		return nil
	}
	known, err := serviceauthority.VerifyGeneration(selected, c.root)
	if err != nil {
		return err
	}
	return serviceauthority.Compare(known, next)
}

func (c *Cache) Install(now time.Time, selected string, response Response) (string, error) {
	generation, err := serviceauthority.VerifyGeneration(response.Certificate, c.root)
	if err != nil {
		return "", err
	}
	ticket, err := serviceauthority.VerifyPairingTicket(response.Ticket, generation, now)
	if err != nil {
		return "", err
	}
	if ticket.Account != c.account || ticket.Credential != c.credential {
		return "", serviceauthority.ErrSignature
	}
	if err := c.check(selected, generation); err != nil {
		return "", err
	}
	if err := serviceauthority.Compare(c.generation, generation); err != nil {
		return "", err
	}
	c.generation = generation
	c.certificate = response.Certificate
	c.bearer = response.Ticket + "." + response.Certificate
	c.expires = time.Unix(int64(ticket.ExpiresAt), 0)
	return c.bearer, nil
}
