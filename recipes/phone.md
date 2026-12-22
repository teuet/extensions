# Answer an Ask from a phone

Open the dashboard link ending in `/#/now?ask=<ask-id>`. Sign in as the
human named on the Ask, select an option, review it, and confirm once.
Someone signed in as a different user cannot answer it. If the Ask has
expired, refresh the view and check its status.

The client uses one fresh action token for each confirmed intent. A double
tap sending the same answer with the same token returns the original result
and records one answer. Changing the request under that token conflicts.
Keep credentials and action tokens out of the link.

If the request times out, the client checks `GET /api/v1/actions/{token}`
as the same signed-in user. A found result means the answer landed. If no
result is recorded, check that the Ask is still open before retrying the
identical request with the same token.
