package relay

import (
	"context"
	"encoding/json"
	"sort"
	"time"

	webhookrelay "github.com/webhookrelay/webhookrelay-go"

	harness "github.com/webhookrelay/agent-server-harness"
)

// A configuration variable holds a credential — that is what it is for, and
// cfg.get() exists so a token never has to be written into function source.
// So the key, and only the key, is what reaches the model. Returning a value
// would put a live token in the context window, in the durable history, and in
// any transcript a reviewer later reads.

type variableShape struct {
	Key     string `json:"key"`
	SetAt   string `json:"set_at,omitempty"`
	Updated string `json:"updated_at,omitempty"`
}

func shapeVariable(v *webhookrelay.Variable) variableShape {
	out := variableShape{Key: v.Key}
	if !v.CreatedAt.IsZero() {
		out.SetAt = v.CreatedAt.UTC().Format(time.RFC3339)
	}
	if !v.UpdatedAt.IsZero() {
		out.Updated = v.UpdatedAt.UTC().Format(time.RFC3339)
	}
	return out
}

func listFunctionConfig(api *webhookrelay.API) harness.Tool {
	return harness.Tool{
		Name: "relay_function_config",
		Purpose: "List the names of a function's configuration variables — the keys its " +
			"code reads with cfg.get(\"KEY\"). Values are never returned: they are " +
			"credentials, and that is the whole reason they live here instead of in the " +
			"source. Check this when a function behaves as though a token were empty, " +
			"and before writing code that depends on a key being present.",
		Params: harness.Object(
			harness.Text("function_id", "The function ID or name.").Required(),
		),
		Needs: see(harness.DomainFunctions),
		Invoke: func(ctx context.Context, args json.RawMessage) (harness.Output, error) {
			a, err := harness.Decode[struct {
				FunctionID string `json:"function_id"`
			}](args)
			if err != nil {
				return harness.Problem("%v", err), nil
			}
			if a.FunctionID == "" {
				return harness.Problem("function_id is required — call relay_functions to find it"), nil
			}
			vars, err := api.WithContext(ctx).ListFunctionConfigurationVariables(
				&webhookrelay.FunctionConfigurationVariablesListOptions{ID: a.FunctionID})
			if err != nil {
				return failed("read the configuration of function "+a.FunctionID, err), nil
			}
			if len(vars) == 0 {
				return harness.Say("This function has no configuration variables, so any " +
					"cfg.get() in its source returns nothing.").As("no configuration"), nil
			}
			shapes := make([]variableShape, 0, len(vars))
			for _, v := range vars {
				shapes = append(shapes, shapeVariable(v))
			}
			sort.Slice(shapes, func(i, j int) bool { return shapes[i].Key < shapes[j].Key })
			return harness.Data(shapes).As("%d configuration keys", len(shapes)), nil
		},
	}
}

func setFunctionConfig(api *webhookrelay.API) harness.Tool {
	return harness.Tool{
		Name: "relay_set_function_config",
		Purpose: "Store a configuration variable a function reads with cfg.get(\"KEY\"). " +
			"This is where a token belongs; never write one into function source. Only " +
			"ever pass a value the user gave you in this conversation — do not invent " +
			"one, do not copy one out of a delivery log, and do not repeat it back in " +
			"your reply. Setting an existing key overwrites it.",
		Params: harness.Object(
			harness.Text("function_id", "The function ID or name.").Required(),
			harness.Text("key", "The variable name, e.g. 'SLACK_TOKEN'.").Required(),
			harness.Text("value", "The value the user supplied. Never invent one.").Required(),
		),
		Needs: change(harness.DomainFunctions),
		Invoke: func(ctx context.Context, args json.RawMessage) (harness.Output, error) {
			a, err := harness.Decode[struct {
				FunctionID string `json:"function_id"`
				Key        string `json:"key"`
				Value      string `json:"value"`
			}](args)
			if err != nil {
				return harness.Problem("%v", err), nil
			}
			if a.FunctionID == "" || a.Key == "" {
				return harness.Problem("function_id and key are both required"), nil
			}
			v, err := api.WithContext(ctx).SetFunctionConfigurationVariable(
				&webhookrelay.SetFunctionConfigRequest{ID: a.FunctionID, Key: a.Key, Value: a.Value})
			if err != nil {
				return failed("set configuration variable "+a.Key, err), nil
			}
			// The result names the key and nothing else — the value must not
			// come back out through the summary a host logs and stores.
			return harness.Data(shapeVariable(v)).
				Plus("The function reads this with cfg.get(%q).", a.Key).
				As("set %s", a.Key), nil
		},
	}
}

func deleteFunctionConfig(api *webhookrelay.API) harness.Tool {
	return harness.Tool{
		Name: "relay_delete_function_config",
		Purpose: "Permanently remove a function's configuration variable. Any function " +
			"reading that key with cfg.get() will get nothing back afterwards.",
		Params: harness.Object(
			harness.Text("function_id", "The function ID or name.").Required(),
			harness.Text("key", "The variable name to remove.").Required(),
		),
		Needs: drop(harness.DomainFunctions),
		Invoke: func(ctx context.Context, args json.RawMessage) (harness.Output, error) {
			a, err := harness.Decode[struct {
				FunctionID string `json:"function_id"`
				Key        string `json:"key"`
			}](args)
			if err != nil {
				return harness.Problem("%v", err), nil
			}
			if a.FunctionID == "" || a.Key == "" {
				return harness.Problem("function_id and key are both required"), nil
			}
			err = api.WithContext(ctx).DeleteFunctionConfigurationVariable(
				&webhookrelay.FunctionConfigurationVariableDeleteOptions{
					ID: a.FunctionID, Key: a.Key,
				})
			if err != nil {
				return failed("delete configuration variable "+a.Key, err), nil
			}
			return harness.Say("Configuration variable "+a.Key+" is gone.").
				As("deleted %s", a.Key), nil
		},
	}
}
