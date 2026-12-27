package profiles

import "github.com/gatework/netops/v2/iface"

// Interfaces returns the shared, immutable CLI interface spelling table.
func Interfaces() iface.Names { return spellings }

// XGE and Te have the same comparison stem but expand differently.
var spellings = func() iface.Names {
	names, err := iface.NewNames(
		iface.Family{Pattern: `bridge-aggregation|bagg`, Stem: "bridge-aggregation", Short: "BAGG", Long: "Bridge-Aggregation"},
		iface.Family{Pattern: `route-aggregation|ragg`, Stem: "route-aggregation", Short: "RAGG", Long: "Route-Aggregation"},
		iface.Family{Pattern: `aggregate|agg`, Stem: "aggregate", Short: "Agg", Long: ""},
		iface.Family{Pattern: `hundredgigabitethernet|hundredgige|hge|100ge|hu`, Stem: "hundredgigabitethernet", Short: "Hu", Long: ""},
		iface.Family{Pattern: `fortygigabitethernet|fortygige|fge|40ge|fo`, Stem: "fortygigabitethernet", Short: "Fo", Long: ""},
		iface.Family{Pattern: `twenty-?fivegigabitethernet|twenty-?fivegige|wge|25ge|twe`, Stem: "twentyfivegigabitethernet", Short: "Twe", Long: ""},
		iface.Family{Pattern: `xge`, Stem: "tengigabitethernet", Short: "Te", Long: "Ten-GigabitEthernet"},
		iface.Family{Pattern: `te`, Stem: "tengigabitethernet", Short: "Te", Long: "TenGigabitEthernet"},
		iface.Family{Pattern: `10ge|xgigabitethernet|ten-gigabitethernet|tengigabitethernet|ten-?gige|xethernet|xe`, Stem: "tengigabitethernet", Short: "Te", Long: ""},
		iface.Family{Pattern: `smartrate-ethernet|se`, Stem: "smartrate-ethernet", Short: "SE", Long: "Smartrate-Ethernet"},
		iface.Family{Pattern: `gigabitethernet|ge|gi|g`, Stem: "gigabitethernet", Short: "Gi", Long: "GigabitEthernet"},
		iface.Family{Pattern: `fastethernet|fa`, Stem: "fastethernet", Short: "Fa", Long: "FastEthernet"},
		iface.Family{Pattern: `ethernet|eth`, Stem: "ethernet", Short: "Eth", Long: "Ethernet"},
		iface.Family{Pattern: `port-channel|po`, Stem: "port-channel", Short: "Po", Long: "port-channel"},
	)
	if err != nil {
		panic(err)
	}
	return names
}()
