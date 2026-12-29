package agentrun

import (
	"flag"
	"fmt"
	"net/url"
	"strings"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

func resourceChoiceFlags(fs *flag.FlagSet) *apiv1.ResourceChoices {
	choices := &apiv1.ResourceChoices{}
	for name, target := range map[string]*string{
		"cpu": &choices.CPU, "memory": &choices.Memory,
		"tmp": &choices.Tmp, "home": &choices.Home,
	} {
		nonemptyFlag(fs, name, "quantity", target)
	}
	return choices
}

func nonemptyFlag(fs *flag.FlagSet, name, kind string, target *string) {
	fs.Func(name, "", func(value string) error {
		if value == "" || *target != "" {
			return fmt.Errorf("--%s takes one nonempty %s", name, kind)
		}
		*target = value
		return nil
	})
}

func resourceChoices(choices *apiv1.ResourceChoices) *apiv1.ResourceChoices {
	if *choices == (apiv1.ResourceChoices{}) {
		return nil
	}
	return choices
}

func setResourceQuery(q url.Values, choices *apiv1.ResourceChoices) {
	if choices == nil {
		return
	}
	for key, value := range map[string]string{
		"cpu": choices.CPU, "memory": choices.Memory,
		"tmp": choices.Tmp, "home": choices.Home,
	} {
		if value != "" {
			q.Set(key, value)
		}
	}
}

const olderOperatorResources = "this operator does not accept resource choices"

func unknownResourcesField(message string) bool {
	return strings.Contains(message, `unknown field "resources"`) ||
		strings.Contains(message, `unknown field \"resources\"`)
}

func resourceCreateRefusal(err error, choices *apiv1.ResourceChoices) error {
	if err != nil && choices != nil && unknownResourcesField(err.Error()) {
		return fail(ExitFailed, "%s", olderOperatorResources)
	}
	return err
}
