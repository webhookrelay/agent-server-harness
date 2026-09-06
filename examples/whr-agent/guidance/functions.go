// Package guidance contains product instructions for the example Webhook Relay agent.
package guidance

const FunctionGuide = "## Writing functions\n\n" +
	"Function code runs against a global request object `r`, with no wrapper — just\n" +
	"top-level statements.\n\n" +
	"Read: `r.body`, `r.method`, `r.path`, `r.rawQuery`, `r.headers`, `r.query`, `r.formData`\n" +
	"Rewrite the forwarded request: `r.setBody(s)`, `r.setHeader(k, v)`, `r.deleteHeader(k)`,\n" +
	"`r.setMethod(m)`, `r.setPath(p)`, `r.setRawQuery(q)`\n" +
	"Control the reply to the caller: `r.setResponseBody(s)`, `r.setResponseStatus(code)`,\n" +
	"`r.setResponseHeader(k, v)`\n" +
	"Drop a request: `r.stopForwarding()`\n" +
	"Also available: `JSON.parse` / `JSON.stringify`, `cfg.get(\"KEY\")` for stored secrets,\n" +
	"and `console.log` / `warn` / `error`.\n\n" +
	"Never hard-code a token in function source. Put it in the function's config and\n" +
	"read it with `cfg.get`.\n\n" +
	"Always run a function against a realistic request before attaching it to " +
	"anything. Read what came back, and fix it if it is wrong. One passing " +
	"realistic example is enough unless it exposes a problem or the user asks " +
	"for more cases. Do not rewrite code after a passing test unless the result " +
	"does not match the request. Do not hand someone code you have not executed."
