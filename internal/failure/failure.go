// Package failure gives every way a run can fail a typed code. The hosted app maps codes to the
// wording on I02 and U-series screens, and an unknown code counts as ours, so it reaches staff.
package failure

import (
	"errors"
	"fmt"
)

// Owner says whose fix it is.
type Owner string

const (
	Yours Owner = "yours"
	Ours  Owner = "ours"
)

// Code is stable: the hosted app's catalog is keyed on it.
type Code string

const (
	OSUnsupported     Code = "os_unsupported"
	ArchUnsupported   Code = "arch_unsupported"
	NotEnoughCPU      Code = "cpu_low"
	NotEnoughMemory   Code = "memory_low"
	NotEnoughDisk     Code = "disk_low"
	DockerUnavailable Code = "docker_unavailable"
	PortInUse         Code = "port_in_use"
	DNSNotPointing    Code = "dns_not_pointing"
	OutboundBlocked   Code = "outbound_blocked"
	DatabaseUnreached Code = "database_unreachable"
	DatabaseAuth      Code = "database_auth"
	DatabaseNotEmpty  Code = "database_not_empty"
	DatabaseFKSetting Code = "database_fk_setting"
	StorageFailed     Code = "storage_failed"
	SMTPFailed        Code = "smtp_failed"
	CertificateFailed Code = "certificate_failed"
	DockerInstall     Code = "docker_install_failed"
	PullFailed        Code = "image_pull_failed"
	ConsoleBuild      Code = "console_build_failed"
	AdminCreate       Code = "admin_create_failed"
	StartFailed       Code = "stack_start_failed"
	DeployFailed      Code = "deploy_failed"
	VerifyFailed      Code = "verify_failed"
	ManifestInvalid   Code = "manifest_invalid"
	SignatureInvalid  Code = "signature_invalid"
	VersionPath       Code = "version_path_invalid"
	EngineTooOld      Code = "engine_too_old"
	ActionNotAcked    Code = "action_not_acknowledged"
	UnhealthyBefore   Code = "unhealthy_before_upgrade"
	BackupFailed      Code = "backup_failed"
	RestoreFailed     Code = "restore_failed"
	RollbackFailed    Code = "rollback_failed"
	// ExtensionsFailed: the installed extensions couldn't be brought in line with this version, usually
	// because one doesn't accept its core yet. The customer updates or removes that extension.
	ExtensionsFailed   Code = "extensions_failed"
	AutomationOff      Code = "automation_off"
	ConfirmationNeeded Code = "confirmation_needed"
	ActionRefused      Code = "action_refused"
	Internal           Code = "internal"
)

var yours = map[Code]bool{
	OSUnsupported: true, ArchUnsupported: true, NotEnoughCPU: true, NotEnoughMemory: true,
	NotEnoughDisk: true, DockerUnavailable: true, PortInUse: true, DNSNotPointing: true,
	OutboundBlocked: true, DatabaseUnreached: true, DatabaseAuth: true, DatabaseNotEmpty: true,
	DatabaseFKSetting: true, StorageFailed: true, SMTPFailed: true, CertificateFailed: true,
	ActionNotAcked: true, AutomationOff: true, ConfirmationNeeded: true, AdminCreate: true,
	ExtensionsFailed: true,
}

// OwnerOf returns whose fix a code is. Anything not listed is ours.
func OwnerOf(c Code) Owner {
	if yours[c] {
		return Yours
	}
	return Ours
}

// Error is a failure with a code and, where one exists, what the customer should do.
type Error struct {
	Code Code
	Msg  string
	Fix  string
	Err  error
}

func (e *Error) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("%s: %s: %v", e.Code, e.Msg, e.Err)
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Msg)
}

func (e *Error) Unwrap() error { return e.Err }

// New makes a coded failure.
func New(c Code, msg string) *Error { return &Error{Code: c, Msg: msg} }

// Wrap makes a coded failure from an error.
func Wrap(c Code, msg string, err error) *Error { return &Error{Code: c, Msg: msg, Err: err} }

// WithFix adds what to do about it.
func (e *Error) WithFix(fix string) *Error { e.Fix = fix; return e }

// CodeOf finds the code in an error chain. An untyped error is Internal.
func CodeOf(err error) Code {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return Internal
}
