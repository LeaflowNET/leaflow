# Changing DNS Records

## `dns/set-record-set` Replaces the Entire Set

- `dns/set-record-set` leaves the record set holding **only** the `values` you pass — any omitted existing record is deleted while returning 200 OK.
- To add one record safely with `set-record-set`, read `dns/get-record-set` first, append the new value, and send the complete list.

## Prefer `dns/modify-record-set` for Incremental Changes

- Use `dns/modify-record-set` when adding, removing, or swapping values without replacing unrelated records (including ACME challenges and concurrent edits):
  ```json
  { "add": ["192.0.2.2"], "remove": ["192.0.2.1"], "ttl": 300 }
  ```
- `add` runs before `remove`, so swapping an address never leaves the name unresolvable. Adding an existing value is rejected; removing an absent value is skipped.

## Credential Selection & Propagation

- In `dns/list-zones`, the same domain can appear under multiple credentials. Pick the entry with `authoritative: true`; if multiple entries have `authoritative: null`, ask the user and pass `credential_id`. Writing to the inactive credential returns 200 but never resolves.
- Writes take effect immediately at the provider, but recursive resolvers cache old values until the previous TTL expires. Do not treat an immediate `dig`/DNS check returning the old value as a failed write. Set TTL 60 on new names when quick subsequent changes are expected.

## Value & Name Syntax

- Record names are relative to the zone: `blog` means `blog.example.com`, `@` is the apex, `*` is a wildcard. Passing `blog.example.com` produces `blog.example.com.example.com`.
- `A` / `AAAA`: `192.0.2.1`, `2001:db8::1`
- `CNAME` / `NS`: absolute name with trailing dot (`target.example.com.`)
- `TXT`: raw text without outer quotes
- `MX`: `<priority> <target.>` (`10 mail.example.com.`)
- `SRV`: `<priority> <weight> <port> <target.>` (`10 20 443 target.example.com.`)
- `CAA`: `0 issue "letsencrypt.org"`
