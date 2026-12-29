package v1alpha1

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"regexp"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"
	kjson "sigs.k8s.io/json"
)

const (
	MaxSessionCPU    = 8000 // millicores
	MaxSessionMemory = 24 << 30
	MaxSessionTmp    = 64 << 30
)

// ValidateResourceChoiceJSON distinguishes an omitted field from an explicit
// null or empty string in submitted choices and ceilings. Stored Sessions use
// the CRD's shape and the quantity checks when resolving their intent.
func ValidateResourceChoiceJSON(data []byte) error {
	var raw *struct {
		CPU    json.RawMessage `json:"cpu"`
		Memory json.RawMessage `json:"memory"`
		Tmp    json.RawMessage `json:"tmp"`
		Home   json.RawMessage `json:"home"`
	}
	strict, err := kjson.UnmarshalStrict(data, &raw)
	if err != nil {
		return err
	}
	if len(strict) > 0 {
		return errors.Join(strict...)
	}
	if raw == nil {
		return errors.New("use a resource choices object")
	}
	for _, field := range []struct {
		name string
		raw  json.RawMessage
	}{
		{"cpu", raw.CPU},
		{"memory", raw.Memory},
		{"tmp", raw.Tmp},
		{"home", raw.Home},
	} {
		if field.raw != nil {
			var value string
			if err := json.Unmarshal(field.raw, &value); err != nil || value == "" {
				return fmt.Errorf("%s must be a nonempty quantity string", field.name)
			}
		}
	}
	return nil
}

// ResourceQuantities holds exact parsed values. Zero means omitted.
type ResourceQuantities struct {
	CPU, Memory, Tmp, Home resource.Quantity
}

// Canonical returns the wire values used for persistence and idempotency.
func (q ResourceQuantities) Canonical() *SessionResources {
	var result SessionResources
	if !q.CPU.IsZero() {
		result.CPU = q.CPU.String()
	}
	if !q.Memory.IsZero() {
		result.Memory = q.Memory.String()
	}
	if !q.Tmp.IsZero() {
		result.Tmp = q.Tmp.String()
	}
	if !q.Home.IsZero() {
		result.Home = q.Home.String()
	}
	return &result
}

func (r SessionComputeResources) AsResources() SessionResources {
	return SessionResources{CPU: r.CPU, Memory: r.Memory, Tmp: r.Tmp}
}

// ParseSessionResources validates the quantities independently of any preset
// or configured ceiling. Only the configured ceilings may be an empty block.
func ParseSessionResources(r *SessionResources, allowEmpty bool) (ResourceQuantities, error) {
	var values ResourceQuantities
	if r == nil {
		return values, nil
	}
	if *r == (SessionResources{}) && !allowEmpty {
		return values, errors.New("choose at least one of cpu, memory, tmp or home")
	}
	for _, field := range []struct {
		name, value string
		maximum     int64
		dest        *resource.Quantity
	}{
		{"cpu", r.CPU, MaxSessionCPU, &values.CPU},
		{"memory", r.Memory, MaxSessionMemory, &values.Memory},
		{"tmp", r.Tmp, MaxSessionTmp, &values.Tmp},
		{"home", r.Home, math.MaxInt64, &values.Home},
	} {
		if field.value == "" {
			continue
		}
		q, err := parseResourceQuantity(field.value, field.name == "cpu", field.maximum)
		if err != nil {
			return ResourceQuantities{}, fmt.Errorf("%s: %w", field.name, err)
		}
		*field.dest = q
	}
	return values, nil
}

// Parse the Kubernetes quantity grammar without ParseQuantity's rounding at
// the nanounit or saturation for oversized binary quantities.
var resourceQuantity = regexp.MustCompile(`^([+]?(?:[0-9]+(?:\.[0-9]*)?|\.[0-9]+))([eE][+-]?[0-9]+|[numkMGTPE]|[KMGTPE]i)?$`)

func parseResourceQuantity(text string, cpu bool, maximum int64) (resource.Quantity, error) {
	invalid := errors.New("use a positive Kubernetes quantity in whole bytes")
	if cpu {
		invalid = errors.New("use a positive Kubernetes quantity in whole millicores")
	}
	if len(text) > 32 {
		return resource.Quantity{}, errors.New("quantity exceeds 32 characters")
	}
	parts := resourceQuantity.FindStringSubmatch(text)
	if parts == nil {
		return resource.Quantity{}, invalid
	}
	value, ok := new(big.Rat).SetString(parts[1])
	if !ok || value.Sign() <= 0 {
		return resource.Quantity{}, invalid
	}
	suffix := parts[2]
	base := int64(10)
	exponent := 0
	switch suffix {
	case "":
	case "n":
		exponent = -9
	case "u":
		exponent = -6
	case "m":
		exponent = -3
	case "k", "M", "G", "T", "P", "E":
		exponent = 3 * (1 + strings.IndexByte("kMGTPE", suffix[0]))
	case "Ki", "Mi", "Gi", "Ti", "Pi", "Ei":
		base = 2
		exponent = 10 * (1 + strings.IndexByte("KMGTPE", suffix[0]))
	default:
		// A larger decimal exponent cannot yield an in-range positive whole
		// unit with a mantissa of at most 32 characters.
		var err error
		exponent, err = strconv.Atoi(suffix[1:])
		if err != nil || exponent < -99 || exponent > 99 {
			return resource.Quantity{}, invalid
		}
	}
	if base == 10 && cpu {
		exponent += 3
	} else if cpu {
		value.Mul(value, big.NewRat(1000, 1))
	}
	if exponent < 0 {
		divisor := new(big.Int).Exp(big.NewInt(base), big.NewInt(int64(-exponent)), nil)
		value.Quo(value, new(big.Rat).SetInt(divisor))
	} else {
		multiplier := new(big.Int).Exp(big.NewInt(base), big.NewInt(int64(exponent)), nil)
		value.Mul(value, new(big.Rat).SetInt(multiplier))
	}
	if !value.IsInt() {
		return resource.Quantity{}, invalid
	}
	if !value.Num().IsInt64() || value.Num().Int64() > maximum {
		bound := resource.NewQuantity(maximum, resource.BinarySI)
		if cpu {
			bound = resource.NewMilliQuantity(maximum, resource.DecimalSI)
		}
		return resource.Quantity{}, fmt.Errorf("quantity exceeds %s", bound.String())
	}
	if cpu {
		return *resource.NewMilliQuantity(value.Num().Int64(), resource.DecimalSI), nil
	}
	return *resource.NewQuantity(value.Num().Int64(), resource.BinarySI), nil
}
