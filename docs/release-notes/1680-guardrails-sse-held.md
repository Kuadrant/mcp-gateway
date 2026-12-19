# Response Guardrails Hold SSE Events Until Checked

When response guardrails apply to a `tools/call` that answers with SSE (`text/event-stream`), the router now checks every event before it reaches the client, on both 2025-11-25 and 2026-07-28. Before, only the final result was checked, and earlier events such as progress and log notifications were sent to the client unchecked.

Notifications are held until the result arrives, then released in order. A server-to-client request, such as `elicitation/create` or `sampling/createMessage`, is checked together with the events held before it and released right away, because the upstream waits on the client's answer. If guardrails blocks or redacts any of these events, the call ends with a tool error. Keep-alive comments are still forwarded straight away. An event containing a lone CR, a BOM at the start of a line, or a line starting with whitespace ends the call with a tool error, because clients don't all read those the same way. So does a response that repeats a member such as `params` or `text` under another case (`PARAMS`, `Text`), or a response that also carries `method` or `params`.

What changes for clients and operators:

- Progress and log notifications no longer arrive while the tool runs. They arrive with the result, or with the next elicitation or sampling request.
- `spec.maxBodyBytes` on the response side now covers everything held for checking, not each SSE event. A tool that sends many notifications before its result may now exceed the limit and end with a tool error. To raise the limit, see [Increase the body size limit](../guides/configure-guardrails.md#increase-the-body-size-limit).
