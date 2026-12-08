// errorMessage is the text to show for a failed request: the server's own
// message when there is one (ApiError carries the JSON "error"), else fallback.
export function errorMessage(e: unknown, fallback = "request failed"): string {
  return e instanceof Error && e.message ? e.message : fallback;
}
