/** ApiError carries enough to render a useful empty state. */
export class ApiError extends Error {
  constructor(
    message: string,
    readonly endpoint: string,
    /** notFound distinguishes "no such run" from "the API is broken". */
    readonly notFound = false,
    /**
     * unreadable marks a reply that arrived and could not be used, as opposed
     * to a control plane that was never reached. The distinction matters to
     * whoever is reading the error: one is "start the server", the other is
     * "this is not the API I think it is".
     */
    readonly unreadable = false,
    /** The HTTP status of a reply that was an error, or 0 if none arrived. */
    readonly status = 0,
  ) {
    super(message);
    this.name = "ApiError";
  }
}
