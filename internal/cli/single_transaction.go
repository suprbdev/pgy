package cli

import (
    "fmt"
    "strconv"
    "strings"

    yaml "gopkg.in/yaml.v3"
)

// singleTransactionMode is the value of --single-transaction,
// PGY_SINGLE_TRANSACTION and migrate.single_transaction.
type singleTransactionMode int

const (
    singleTransactionOff singleTransactionMode = iota // each migration commits on its own
    singleTransactionOn                               // one transaction; migrations marked no-transaction are refused
    singleTransactionAll                              // one transaction, including marked migrations that can run in it
)

func singleTransactionFromBool(on bool) singleTransactionMode {
    if on { return singleTransactionOn }
    return singleTransactionOff
}

// singleTransactionFromEnv reads PGY_SINGLE_TRANSACTION. Like the other
// switches in the environment, a value it doesn't know is off.
func singleTransactionFromEnv(v string) singleTransactionMode {
    if strings.EqualFold(strings.TrimSpace(v), "all") { return singleTransactionAll }
    return singleTransactionFromBool(isTruthy(v))
}

// String implements pflag.Value.
func (m *singleTransactionMode) String() string {
    switch *m {
    case singleTransactionOn:
        return "true"
    case singleTransactionAll:
        return "all"
    }
    return "false"
}

// Set implements pflag.Value.
func (m *singleTransactionMode) Set(v string) error {
    if strings.EqualFold(v, "all") {
        *m = singleTransactionAll
        return nil
    }
    on, err := strconv.ParseBool(v)
    if err != nil { return fmt.Errorf("must be true, false or all") }
    *m = singleTransactionFromBool(on)
    return nil
}

// Type implements pflag.Value.
func (m *singleTransactionMode) Type() string { return "mode" }

// UnmarshalYAML accepts a boolean or "all".
func (m *singleTransactionMode) UnmarshalYAML(n *yaml.Node) error {
    if n.Kind == yaml.ScalarNode && strings.EqualFold(n.Value, "all") {
        *m = singleTransactionAll
        return nil
    }
    var on bool
    if err := n.Decode(&on); err != nil {
        return fmt.Errorf("line %d: migrate.single_transaction must be true, false or all, got %q", n.Line, n.Value)
    }
    *m = singleTransactionFromBool(on)
    return nil
}
