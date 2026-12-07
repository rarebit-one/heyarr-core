## heyarr vault purge

Release every legacy vault placement pin so GC can reclaim it (#823)

### Synopsis

Remove every placement pin and every placement taken from a sibling on this
media node, recording release intent for each blob nothing else wants (#779,
ADR-0114), so a later "heyarr gc --honour-releases --apply" can reclaim its
last copy.

On a media node every placement pin and taken placement is legacy vault: the
media profile mounts no vault routes and runs no placement exchange. Since no
device or sibling can reach them any more, nothing else would ever release
them, and GC's last-copy rule would keep the bytes forever.

Bytes from an upload that predates their catalog row (#659) are adopted first,
so their release waits out the grace window like any other.

Library media is never released. A pin on a blob that an asset, a scanned
library file or a ready thumbnail reaches is removed, and the bytes stay.

Like gc, this works on this node's database directly, as host administration,
and changes nothing unless you pass --yes. Run it as the service's user.

After a real run:

  heyarr gc --honour-releases --apply    starts each released blob's grace window
  (wait out the window; the default is a week)
  heyarr gc --honour-releases --apply    reclaims them, with the basis "released"

It refuses on the personal profile, where pins are devices' live retention
decisions.

```
heyarr vault purge [flags]
```

### Options

```
      --json[=true|false]   emit machine-readable JSON
      --yes[=true|false]    remove the pins; without it nothing is changed
```

### Options inherited from parent commands

```
  -c, --config string   path to the configuration file (default: $HEYARR_CONFIG, else /etc/heyarr/config.yaml if present, else built-in defaults plus HEYARR_ environment)
```

### See also

* [heyarr vault](heyarr_vault.md)	 - Retire the legacy vault data a media node still holds (#823)
