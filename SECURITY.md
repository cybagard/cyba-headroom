# Security

## Reporting a vulnerability

Report a vulnerability in private through GitHub. On the repository page, open **Security**, then **Report a vulnerability**. Do not open a public issue for a vulnerability.

The form is at <https://github.com/cybagard/cyba-headroom/security/advisories/new>. [`.well-known/security.txt`](.well-known/security.txt) gives the same contact in the RFC 9116 format.

## What headroom contacts and stores

headroom reads the `/api/ps` endpoint of Ollama only while an `ollama serve` process runs. It never contacts a host that is not this Mac. A host is this Mac when it is a loopback address or `localhost`.

The daemon writes the sample files with mode 0600. The samples hold these data:

- memory figures;
- the load average and the core count of the Mac;
- the name and path of each worktree;
- the state of each agent in a worktree;
- container names and images;
- bind-mount paths;
- the Compose working directory of a container;
- Tart VM names, shared directories and the directory that started the VM;
- model names;
- the names of containers and VMs that started without a check.

The samples hold no other container labels. They never hold environment or command lines.

The daemon also writes an audit log, with mode 0600 in a directory with mode 0700. The audit log holds one record for each call that the daemon answers. The daemon compresses the file of a day after that day and deletes it after 90 days. To change these settings, see [Configuration](README.md#configuration). A record holds these data:

- the time, the decision and the reasons for it;
- the ID of the worktree, which contains its path, and how the daemon found it;
- the kind of the call, its subcommand and the first words of the command, three at most;
- the memory figures and the memory pressure of the decision;
- the lease ID, the ticket and the reply status of the call.

The first words stop before the first flag and before a word that contains `=` or `@`. They can include the name of an image, a container, a Compose service or a VM. For `headroom check -- cmd...`, they can include plain arguments, so a secret that is a plain second or third word is stored. The text of a reason can name containers and VMs. The text of a `vm_slots` reason can also name the worktree that holds each macOS VM and give the state of its agents. The audit log never holds flags, words of the command after the third, environment or the working directory of the call.
