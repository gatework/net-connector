// Package driver defines what a vendor platform is to the connector.
//
// A Driver is the minimum: a platform key and its terminal Grammar.
// Everything else a platform can do is an optional capability interface,
// discovered with [As] through decorators, so a platform declares what it
// has evidence for and nothing more:
//
//		Classifier      recognizes the platform from inventory identity
//		Detector        recognizes the platform from a read-only probe
//		ConfigReader    reads the running configuration
//		Saver           persists the running configuration
//		Committer       commits a candidate configuration (Junos, PAN-OS)
//		Candidate       opens and edits a private candidate (Junos)
//		CandidatePolicy declares the accepted edit verbs and sharing model
//	 SharedLocker    renders lock actions for a shared candidate (PAN-OS)
//	 Confirmer       confirms a pending commit by unique device revision
//		Checkpointer    takes and restores configuration checkpoints
//		Exporter        uploads configuration through a declared protocol
//		ExportDescriber reports supported formats, protocols and constraints
//		LoginInspector  reads initial HA state from the login banner or prompt
//		PromptInspector reads HA state changes from subsequent prompts
//		ReadOnly        decides whether a command only reads
//
// Capabilities return data (commands and Procedures); the terminal engine
// executes and judges them, so vendor packages contain no expect loops.
package driver
