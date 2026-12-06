/** Wall time spent in the coordinator, including asynchronous waits. */
export async function withRunTiming(
  request: Request,
  name: string,
  operation: () => Promise<Response>,
): Promise<Response> {
  if (!/^\/v1\/runs(?:\/|$)/.test(new URL(request.url).pathname)) return operation();
  const started = performance.now();
  const response = await operation();
  const headers = new Headers(response.headers);
  headers.append("Server-Timing", `${name};dur=${(performance.now() - started).toFixed(1)}`);
  return new Response(response.body, {
    status: response.status,
    statusText: response.statusText,
    headers,
  });
}
