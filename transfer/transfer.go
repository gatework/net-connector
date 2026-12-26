// Package transfer is the contract between a session that makes a device
// upload a file and the server that receives it. The session reserves a
// one-time file name, tells the device to upload under that name, and
// waits for the server's receipt: evidence of the file's arrival that does
// not depend on what the device printed.
//
// transfer/tftp implements Receiver; package connector consumes it.
package transfer

import (
	"context"
	"net/netip"
	"time"
)

// Receipt is the server-side evidence of one received file.
type Receipt struct {
	// File is the reserved name the device uploaded to.
	File string `json:"file"`
	// Path is where the server stored the file. The caller owns it.
	Path   string `json:"path"`
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256"`
	// Peer is the address the upload came from.
	Peer netip.Addr `json:"peer"`
	At   time.Time  `json:"at"`
}

// Reservation is one expected upload.
type Reservation interface {
	// File is the name the device must upload to.
	File() string
	// Wait returns the receipt once the upload completed. It fails when
	// the upload fails, ctx ends or the reservation expires.
	Wait(ctx context.Context) (Receipt, error)
	// Cancel releases the name; a later upload to it is refused.
	Cancel()
}

// RecoverableReservation allows the owner to settle an upload that passed
// its commit point before Cancel. Wait can be retried after cancellation or
// timeout. Successful Wait transfers ownership of the file to the caller.
// Release abandons an unclaimed file, even if it has yet to be published.
// Wait and Release are safe to race. A delivered file is never removed by
// Release. Other receivers must dispose of undelivered uploads themselves.
//
//nolint:iface // optional handoff between the TFTP receiver and connector.Backup
type RecoverableReservation interface {
	Reservation
	Release() error
}

// Receiver receives device uploads.
type Receiver interface {
	// Address is the server address as the devices reach it.
	Address() string
	// Reserve expects one upload labelled label (a device name, used in
	// the file name). When peer is valid, an upload from another address
	// is refused.
	Reserve(label string, peer netip.Addr) (Reservation, error)
}

// FixedReceiver also receives uploads from devices that choose their own
// basename. Each reservation requires a specific peer. Different peers may
// use the same name concurrently and receive independent local files.
//
//nolint:iface // the optional contract between transfer/tftp and package connector
type FixedReceiver interface {
	Receiver
	ReserveFile(name string, peer netip.Addr) (Reservation, error)
}
