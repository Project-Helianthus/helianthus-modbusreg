package driver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"

	modbus "github.com/Project-Helianthus/helianthus-modbus"
	"github.com/Project-Helianthus/helianthus-modbusreg/tesla"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// The causes are fixed texts and system error texts. None of them names an
// address, a port or a device path.
const (
	causeRefused       = "the connection was refused"
	causeUnreachable   = "the device is unreachable"
	causeNotOpened     = "the connection could not be opened"
	causeDialTimeout   = "the connection attempt timed out"
	causePortNotOpened = "the serial port could not be opened"
	causeNoAnswer      = "the device did not answer in time"
	causeClosed        = "the device closed the connection"
	causeSerialLost    = "the serial connection was closed or lost"
	causeNotSent       = "the request could not be sent to the device"
	causeInvalidReply  = "the answer of the device is not a valid Modbus reply"
	causeOtherDevice   = "the answer is not that of the expected device"
	causeActivation    = "the charger activation failed"
)

// StartFailure is the error of a start that the host either retries, with a
// class and a short cause, or reports as a rejected configuration.
type StartFailure struct {
	err      error
	detail   semdriver.FailureDetail
	rejected bool
}

var (
	_ semdriver.DetailedFailure       = (*StartFailure)(nil)
	_ semdriver.RejectedConfiguration = (*StartFailure)(nil)
)

func (failure *StartFailure) Error() string { return failure.err.Error() }

// Unwrap returns the error that ended the start.
func (failure *StartFailure) Unwrap() error { return failure.err }

// Retryable reports whether the host may retry the start.
func (failure *StartFailure) Retryable() bool { return !failure.rejected }

// ConfigRejected reports whether the configured options or transport settings
// were refused.
func (failure *StartFailure) ConfigRejected() bool { return failure.rejected }

// FailureDetail returns the class and cause of a retryable failure. A rejected
// configuration has none.
func (failure *StartFailure) FailureDetail() semdriver.FailureDetail { return failure.detail }

func rejectedConfiguration(err error) error {
	if err == nil {
		return nil
	}
	return &StartFailure{err: err, rejected: true}
}

func retryableStart(err error, class semdriver.FailureClass, cause string) error {
	return &StartFailure{err: err, detail: semdriver.FailureDetail{Class: class, Cause: cause}}
}

// systemErrorText returns the text of the system error number in err, and an
// empty string when err holds none. The registry imports no system package, so
// the number is recognized by its methods and compared by its text.
func systemErrorText(err error) string {
	var number interface {
		error
		Is(error) bool
		Temporary() bool
		Timeout() bool
	}
	if errors.As(err, &number) {
		return number.Error()
	}
	return ""
}

// dialFailure describes a connection that was not established.
func dialFailure(err error) error {
	if isTimeout(err) {
		return retryableStart(err, semdriver.FailureTimeout, causeDialTimeout)
	}
	switch systemErrorText(err) {
	case "connection refused":
		return retryableStart(err, semdriver.FailureDialFailed, causeRefused)
	case "network is unreachable", "no route to host":
		return retryableStart(err, semdriver.FailureDialFailed, causeUnreachable)
	}
	return retryableStart(err, semdriver.FailureDialFailed, causeNotOpened)
}

// serialOpenFailure describes a serial port that did not open. Settings that the
// transport refuses before it opens the port are a rejected configuration.
func serialOpenFailure(err error) error {
	var protocol *modbus.ProtocolError
	if errors.As(err, &protocol) && protocol.Kind == modbus.ErrorInvalidRequest {
		return rejectedConfiguration(err)
	}
	return retryableStart(err, semdriver.FailureDialFailed, serialOpenCause(err))
}

func serialOpenCause(err error) string {
	if text := systemErrorText(err); text != "" {
		return causePortNotOpened + ": " + text
	}
	return causePortNotOpened
}

// deviceFailure describes a failed exchange with the device during a start. An
// error that is no transport or protocol failure means that the device is not
// the expected one. A canceled start stays as it is.
func deviceFailure(err error) error {
	var failure *StartFailure
	if err == nil || errors.As(err, &failure) || errors.Is(err, context.Canceled) {
		return err
	}
	if class, cause, ok := exchangeFailure(err); ok {
		return retryableStart(err, class, cause)
	}
	return retryableStart(err, semdriver.FailureOther, causeOtherDevice)
}

// transportFailure describes err when it is a transport or protocol failure and
// returns any other error unchanged.
func transportFailure(err error) error {
	var failure *StartFailure
	if err == nil || errors.As(err, &failure) {
		return err
	}
	if class, cause, ok := exchangeFailure(err); ok {
		return retryableStart(err, class, cause)
	}
	return err
}

func exchangeFailure(err error) (semdriver.FailureClass, string, bool) {
	var protocol *modbus.ProtocolError
	isProtocol := errors.As(err, &protocol)
	var frame *modbus.TCPFrameError
	var write *modbus.TransportWriteError
	switch {
	case isProtocol && protocol.Kind == modbus.ErrorExceptionResponse:
		return semdriver.FailureOther, fmt.Sprintf("the device answered with Modbus exception %d", protocol.ExceptionCode), true
	case isTimeout(err):
		return semdriver.FailureTimeout, causeNoAnswer, true
	case isClosed(err):
		return semdriver.FailureTransportClosed, causeClosed, true
	case errors.As(err, &frame), isProtocol && protocol.Kind == modbus.ErrorMalformedResponse:
		return semdriver.FailureOther, causeInvalidReply, true
	case errors.As(err, &write):
		return semdriver.FailureTransportClosed, causeNotSent, true
	}
	return "", "", false
}

func isTimeout(err error) bool {
	var timeout interface{ Timeout() bool }
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) ||
		errors.As(err, &timeout) && timeout.Timeout()
}

func isClosed(err error) bool {
	for _, closed := range []error{io.EOF, io.ErrUnexpectedEOF, io.ErrClosedPipe, fs.ErrClosed} {
		if errors.Is(err, closed) {
			return true
		}
	}
	switch systemErrorText(err) {
	case "connection reset by peer", "software caused connection abort", "broken pipe", "input/output error",
		// A serial device that is gone, as Linux and then as macOS name it.
		"no such device or address", "no such device",
		"device not configured", "operation not supported by device":
		return true
	}
	return false
}

// chargerFailure adds the class and cause to a failed charger lifecycle. It
// leaves the decision to retry with the error it wraps.
type chargerFailure struct {
	error
	detail semdriver.FailureDetail
}

func (failure chargerFailure) Unwrap() error { return failure.error }

func (failure chargerFailure) FailureDetail() semdriver.FailureDetail { return failure.detail }

func describeChargerFailure(err error) error {
	activation := errors.Is(err, tesla.ErrTeslaGen3HSCActivationFailed)
	if !activation && !errors.Is(err, tesla.ErrTeslaGen3ReadAcquisitionUnavailable) {
		return err
	}
	// Without an activation the endpoint did not open.
	detail := semdriver.FailureDetail{Class: semdriver.FailureDialFailed, Cause: serialOpenCause(err)}
	if activation {
		detail = semdriver.FailureDetail{Class: semdriver.FailureOther, Cause: causeActivation}
		if class, cause, ok := exchangeFailure(err); ok {
			detail = semdriver.FailureDetail{Class: class, Cause: cause}
		}
	}
	return chargerFailure{error: err, detail: detail}
}
