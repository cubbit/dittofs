// nfs-rename URL FROM TO: renames FROM to TO, paths in the export URL names, over NFS; libnfs-utils
// has no rename.
//   nfs-rename 'nfs://127.0.0.1/w?version=4&uid=1000&gid=1000' /a /b
#include <stdio.h>
#include <sys/time.h>
#include <nfsc/libnfs.h>

int main(int argc, char **argv) {
    if (argc != 4) {
        fprintf(stderr, "usage: nfs-rename URL FROM TO\n");
        return 2;
    }
    struct nfs_context *nfs = nfs_init_context();
    struct nfs_url *url = nfs_parse_url_dir(nfs, argv[1]);
    if (url == NULL || nfs_mount(nfs, url->server, url->path) != 0 || nfs_rename(nfs, argv[2], argv[3]) != 0) {
        fprintf(stderr, "nfs-rename: %s\n", nfs_get_error(nfs));
        return 1;
    }
    return 0;
}
