package firewall

import (
	"github.com/google/nftables"
	"github.com/google/nftables/expr"
	"github.com/pkg/errors"

	"github.com/outofforest/cloudless/pkg/host/firewall/rules"
)

const (
	tableName               = "cloudless"
	filterInputChainName    = "filter_input"
	filterOutputChainName   = "filter_output"
	filterForwardChainName  = "filter_forward"
	natOutputChainName      = "nat_output"
	natPreroutingChainName  = "nat_prerouting"
	natPostroutingChainName = "nat_postrouting"
)

// EnsureChains ensures the firewall foundation.
func EnsureChains() (Chains, error) {
	c := &nftables.Conn{}

	nfTableV6 := c.AddTable(&nftables.Table{
		Name:   tableName,
		Family: nftables.TableFamilyIPv6,
	})
	nfTableV4 := c.AddTable(&nftables.Table{
		Name:   tableName,
		Family: nftables.TableFamilyIPv4,
	})
	filterInputChainV6 := c.AddChain(&nftables.Chain{
		Name:     filterInputChainName,
		Table:    nfTableV6,
		Type:     nftables.ChainTypeFilter,
		Hooknum:  nftables.ChainHookInput,
		Priority: nftables.ChainPriorityFilter,
		Policy:   new(nftables.ChainPolicyDrop),
	})
	dropFilterInputChainV4 := c.AddChain(&nftables.Chain{
		Name:     "drop_" + filterInputChainName,
		Table:    nfTableV4,
		Type:     nftables.ChainTypeFilter,
		Hooknum:  nftables.ChainHookInput,
		Priority: nftables.ChainPriorityFilter,
		Policy:   new(nftables.ChainPolicyAccept),
	})
	filterInputChainV4 := c.AddChain(&nftables.Chain{
		Name:     filterInputChainName,
		Table:    nfTableV4,
		Type:     nftables.ChainTypeFilter,
		Hooknum:  nftables.ChainHookInput,
		Priority: new(*nftables.ChainPriorityFilter + 1),
		Policy:   new(nftables.ChainPolicyDrop),
	})
	c.AddChain(&nftables.Chain{
		Name:     filterOutputChainName,
		Table:    nfTableV6,
		Type:     nftables.ChainTypeFilter,
		Hooknum:  nftables.ChainHookOutput,
		Priority: nftables.ChainPriorityFilter,
		Policy:   new(nftables.ChainPolicyAccept),
	})
	c.AddChain(&nftables.Chain{
		Name:     filterOutputChainName,
		Table:    nfTableV4,
		Type:     nftables.ChainTypeFilter,
		Hooknum:  nftables.ChainHookOutput,
		Priority: nftables.ChainPriorityFilter,
		Policy:   new(nftables.ChainPolicyAccept),
	})
	c.AddChain(&nftables.Chain{
		Name:     filterForwardChainName,
		Table:    nfTableV6,
		Type:     nftables.ChainTypeFilter,
		Hooknum:  nftables.ChainHookForward,
		Priority: nftables.ChainPriorityFilter,
		Policy:   new(nftables.ChainPolicyDrop),
	})
	dropFilterForwardChainV4 := c.AddChain(&nftables.Chain{
		Name:     "drop_" + filterForwardChainName,
		Table:    nfTableV4,
		Type:     nftables.ChainTypeFilter,
		Hooknum:  nftables.ChainHookForward,
		Priority: nftables.ChainPriorityFilter,
		Policy:   new(nftables.ChainPolicyAccept),
	})
	filterForwardChainV4 := c.AddChain(&nftables.Chain{
		Name:     filterForwardChainName,
		Table:    nfTableV4,
		Type:     nftables.ChainTypeFilter,
		Hooknum:  nftables.ChainHookForward,
		Priority: new(*nftables.ChainPriorityFilter + 1),
		Policy:   new(nftables.ChainPolicyDrop),
	})
	natOutputChainV4 := c.AddChain(&nftables.Chain{
		Name:     natOutputChainName,
		Table:    nfTableV4,
		Type:     nftables.ChainTypeNAT,
		Hooknum:  nftables.ChainHookOutput,
		Priority: nftables.ChainPriorityNATSource,
		Policy:   new(nftables.ChainPolicyAccept),
	})
	natPreroutingChainV4 := c.AddChain(&nftables.Chain{
		Name:     natPreroutingChainName,
		Table:    nfTableV4,
		Type:     nftables.ChainTypeNAT,
		Hooknum:  nftables.ChainHookPrerouting,
		Priority: nftables.ChainPriorityNATDest,
		Policy:   new(nftables.ChainPolicyAccept),
	})
	natPostroutingChainV4 := c.AddChain(&nftables.Chain{
		Name:     natPostroutingChainName,
		Table:    nfTableV4,
		Type:     nftables.ChainTypeNAT,
		Hooknum:  nftables.ChainHookPostrouting,
		Priority: nftables.ChainPriorityNATSource,
		Policy:   new(nftables.ChainPolicyAccept),
	})

	dropSetV4 := &nftables.Set{
		Table:    dropFilterInputChainV4.Table,
		Name:     "dropped_sources",
		KeyType:  nftables.TypeIPAddr,
		Interval: true, // allows CIDR ranges
	}

	if err := c.AddSet(dropSetV4, nil); err != nil {
		return Chains{}, err
	}

	dropExprs := []expr.Any{
		&expr.Payload{
			DestRegister: 1,
			Base:         expr.PayloadBaseNetworkHeader,
			Offset:       12,
			Len:          4,
		},
		&expr.Lookup{SourceRegister: 1, SetName: dropSetV4.Name, SetID: dropSetV4.ID},
		&expr.Counter{},
		&expr.Verdict{Kind: expr.VerdictDrop},
	}
	c.AddRule(&nftables.Rule{
		Table: dropFilterInputChainV4.Table,
		Chain: dropFilterInputChainV4,
		Exprs: dropExprs,
	})
	c.AddRule(&nftables.Rule{
		Table: dropFilterForwardChainV4.Table,
		Chain: dropFilterForwardChainV4,
		Exprs: dropExprs,
	})

	c.AddRule(&nftables.Rule{
		Table: nfTableV6,
		Chain: filterInputChainV6,
		Exprs: rules.Expressions(
			rules.Protocol("icmpv6"),
			rules.Accept(),
		),
	})

	c.AddRule(&nftables.Rule{
		Table: nfTableV4,
		Chain: filterInputChainV4,
		Exprs: rules.Expressions(
			rules.Protocol("icmpv4"),
			rules.Accept(),
		),
	})

	c.AddRule(&nftables.Rule{
		Table: nfTableV6,
		Chain: filterInputChainV6,
		Exprs: rules.Expressions(
			rules.ConnectionEstablished(),
			rules.Accept(),
		),
	})

	c.AddRule(&nftables.Rule{
		Table: nfTableV4,
		Chain: filterInputChainV4,
		Exprs: rules.Expressions(
			rules.ConnectionEstablished(),
			rules.Accept(),
		),
	})

	c.AddRule(&nftables.Rule{
		Table: nfTableV4,
		Chain: filterInputChainV4,
		Exprs: rules.Expressions(
			rules.IncomingInterface("lo"),
			rules.LocalSourceAddress(),
			rules.Accept(),
		),
	})

	if err := c.Flush(); err != nil {
		return Chains{}, errors.WithStack(err)
	}
	return Chains{
		V4Drop:           dropSetV4,
		V4FilterInput:    filterInputChainV4,
		V4FilterForward:  filterForwardChainV4,
		V4NATOutput:      natOutputChainV4,
		V4NATPrerouting:  natPreroutingChainV4,
		V4NATPostrouting: natPostroutingChainV4,
		V6FilterInput:    filterInputChainV6,
	}, nil
}

// Chains is the list of chains to be used for rules.
type Chains struct {
	V4Drop           *nftables.Set
	V4FilterInput    *nftables.Chain
	V4FilterForward  *nftables.Chain
	V4NATOutput      *nftables.Chain
	V4NATPrerouting  *nftables.Chain
	V4NATPostrouting *nftables.Chain
	V6FilterInput    *nftables.Chain
}

// RuleSource generates firewall rules.
type RuleSource func(chains Chains) ([]*nftables.Rule, error)
