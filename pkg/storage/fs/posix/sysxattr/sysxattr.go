// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

// Package sysxattr names the extended attributes of the kernel and of other tools that posix
// handles when it replaces a file, e.g. to keep its ACL, or sets up in tests.
package sysxattr

const (
	// POSIXACLAccess is the xattr that holds the POSIX ACL of a file, as set by setfacl
	POSIXACLAccess = "system.posix_acl_access"
	// POSIXACLDefault is the xattr that holds the default POSIX ACL of a directory, which new
	// files and directories in it inherit
	POSIXACLDefault = "system.posix_acl_default"
	// NFS4ACL is the xattr in which the Linux NFS client shows the NFSv4 ACL of a file on an
	// NFSv4 mount (the acl attribute of NFSv4.0)
	NFS4ACL = "system.nfs4_acl"
	// NFS4DACL is the xattr in which the Linux NFS client shows the discretionary ACL of a file,
	// the dacl attribute of NFSv4.1
	NFS4DACL = "system.nfs4_dacl"
	// NFS4SACL is the xattr in which the Linux NFS client shows the system ACL of a file, the
	// sacl attribute of NFSv4.1, which only controls auditing
	NFS4SACL = "system.nfs4_sacl"
	// Capability holds the file capabilities of an executable, privileges for whoever runs it
	Capability = "security.capability"
	// IMA holds the hash or signature of the content of a file, which IMA appraisal checks before
	// the file is used
	IMA = "security.ima"
	// EVM protects the security.* xattrs and the owner and mode of a file against offline
	// changes, with an HMAC or signature over them
	EVM = "security.evm"
)
