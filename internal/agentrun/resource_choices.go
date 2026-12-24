package agentrun

import (
	"flag"
	"fmt"
	"net/url"
	"strings"

	"github.com/thaynes43/dev-env/api/v1alpha1"
)

func resourceChoiceFlags(fs *flag.FlagSet) *v1alpha1.SessionResources {
	choices := &v1alpha1.SessionResources{}
	for name, target := range map[string]*string{
		"cpu": &choices.CPU, "memory": &choices.Memory,
		"tmp": &choices.Tmp, "home": &choices.Home,
	} {
		fs.Func(name, "", func(value string) error {
			if value == "" || *target != "" {
				return fmt.Errorf("--%s takes one nonempty quantity", name)
			}
			*target = value
			return nil
		})
	}
	return choices
}

func resourceChoices(choices *v1alpha1.SessionResources) *v1alpha1.SessionResources {
	if *choices == (v1alpha1.SessionResources{}) {
		return nil
	}
	return choices
}

func setResourceQuery(q url.Values, choices *v1alpha1.SessionResources) {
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

func resourceCreateRefusal(err error, choices *v1alpha1.SessionResources) error {
	if err != nil && choices != nil && unknownResourcesField(err.Error()) {
		return fail(ExitFailed, "%s", olderOperatorResources)
	}
	return err
}
