// Package vendors assembles the built-in platform registry.
//
// All platforms support configuration reads, identity classification and a
// read-only command policy. The remaining capabilities are listed in
// classification order. HA state comes from the login banner on Alteon and
// from the initial and subsequent prompts on PAN-OS and StoneOS.
//
//	key           type               additional capabilities
//	h3c_wireless  h3c.Wireless       save, export, detect
//	h3c           h3c.Switch         save, export, detect
//	cisco_nxos    cisco.NXOS         save, export, checkpoint, detect
//	cisco_ios     cisco.IOS          save, export, detect
//	radware       radware.Alteon     export, login
//	palo_alto     paloalto.PANOS     export, commit, login, detect
//	huawei        huawei.VRP         save, export, detect
//	hillstone     hillstone.StoneOS  save, export, login, detect
//	centec        centec.CNOS        save, export, detect
//	topsec        topsec.TOS         none
//	fortinet      fortinet.FortiOS   export, detect
//	juniper       juniper.Junos      export, commit, candidate, confirm_commit, detect
//
// Declared capabilities follow the dialogue evidence carried over from the
// retired implementation; none is proven on real devices by unit tests.
package vendors

import (
	"sync"

	"github.com/gatework/net-connector/driver"
	"github.com/gatework/net-connector/vendors/centec"
	"github.com/gatework/net-connector/vendors/cisco"
	"github.com/gatework/net-connector/vendors/fortinet"
	"github.com/gatework/net-connector/vendors/h3c"
	"github.com/gatework/net-connector/vendors/hillstone"
	"github.com/gatework/net-connector/vendors/huawei"
	"github.com/gatework/net-connector/vendors/juniper"
	"github.com/gatework/net-connector/vendors/paloalto"
	"github.com/gatework/net-connector/vendors/radware"
	"github.com/gatework/net-connector/vendors/topsec"
)

// Builtin returns the built-in registry. The order is the inventory
// classification priority: specific platforms (wireless controllers,
// NX-OS) come before their general family.
func Builtin() *driver.Registry {
	r := builtin()
	return &r
}

// The catalog is built once and never exposed through a shared pointer.
// Each caller owns its registry value. The immutable contents are shared.
var builtin = sync.OnceValue(func() driver.Registry {
	r, err := driver.NewRegistry(
		h3c.NewWireless(), h3c.New(), cisco.NewNXOS(), cisco.NewIOS(), radware.New(),
		paloalto.New(), huawei.New(), hillstone.New(), centec.New(), topsec.New(),
		fortinet.New(), juniper.New(),
	)
	if err != nil {
		panic(err)
	}
	return *r
})
