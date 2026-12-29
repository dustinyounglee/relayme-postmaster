// SMTP reply helpers.
package smtpserver

import (
	"errors"
	"fmt"
	"strings"
)

// SMTPError lets callbacks return a specific SMTP reply. Enhanced is optional
// and must be formatted as an RFC 3463 status code (for example, "5.7.8").
type SMTPError struct {
	Code     int
	Enhanced string
	Message  string
}

func (e *SMTPError) Error() string {
	if e == nil {
		return ""
	}
	if e.Enhanced != "" {
		return fmt.Sprintf("%d %s %s", e.Code, e.Enhanced, e.Message)
	}
	return fmt.Sprintf("%d %s", e.Code, e.Message)
}

func replyForError(err error) SMTPError {
	var smtpErr *SMTPError
	if errors.As(err, &smtpErr) && smtpErr != nil && smtpErr.Code >= 400 && smtpErr.Code <= 599 && validReplyText(smtpErr.Message) && (smtpErr.Enhanced == "" || validEnhancedCode(smtpErr.Enhanced)) {
		return *smtpErr
	}
	return SMTPError{Code: 451, Enhanced: "4.3.0", Message: "Requested action aborted: local error in processing"}
}

func validReplyText(value string) bool {
	if value == "" {
		return false
	}
	for _, b := range []byte(value) {
		if b < 32 || b > 126 {
			return false
		}
	}
	return true
}

func validEnhancedCode(value string) bool {
	if len(value) != 5 || value[1] != '.' || value[3] != '.' {
		return false
	}
	return value[0] >= '2' && value[0] <= '5' && value[2] >= '0' && value[2] <= '9' && value[4] >= '0' && value[4] <= '9' && !strings.ContainsAny(value, "\r\n")
}
