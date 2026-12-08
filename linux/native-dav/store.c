/* Bounded bridge from threaded DAV to the process-oriented storage core.
 * Two single-threaded supervisors, forked at startup, fork one disposable
 * job each. No core/SQLite calls after fork from a threaded HTTP process.
 * A socket byte transfers exclusive ownership of a fixed-size shared mailbox.
 * No catalog handles, proofs, file descriptors or directory lists are cached. */
#ifndef _DARWIN_C_SOURCE
#define _DARWIN_C_SOURCE 1
#endif
#include "../core/okd.h"
#include "store.h"
#ifdef __APPLE__
#include <libproc.h>
#include <sys/event.h>
#endif
#include <dirent.h>
#include <errno.h>
#include <fcntl.h>
#include <inttypes.h>
#include <limits.h>
#include <poll.h>
#include <pthread.h>
#include <signal.h>
#include <stdlib.h>
#include <string.h>
#include <sys/file.h>
#include <sys/mman.h>
#include <sys/resource.h>
#include <sys/socket.h>
#include <sys/stat.h>
#include <sys/wait.h>
#include <time.h>
#include <unistd.h>

#define LANES 2
#define STREAMS 16
#define LISTINGS 16
#ifndef ND_MAX_CHILDREN
#define ND_MAX_CHILDREN 4096
#endif
#define CHILDREN ND_MAX_CHILDREN
#define JSON_LIMIT (4u << 20)
#define DAV_PATH (OKD_MAX_NAME + OKD_MAX_PATH + 3)
#ifndef ND_JOB_SECONDS
#define ND_JOB_SECONDS 60
#endif

typedef struct {
    char name[OKD_MAX_NAME+1], id[OKD_ID_HEX+1], sha[OKD_SHA_HEX+1];
    int64_t mtime;
    uint64_t size;
} row;
typedef struct {
    char path[DAV_PATH];
    int opening, children, ranged;
    row expected;
    uint64_t start, length;
    int status;
    size_t count;
    row self, child[CHILDREN];
} job;
typedef struct {
    job *j;
    int fd, busy;
    pid_t pid;
    char dir[PATH_MAX], body[PATH_MAX];
} lane;
static lane lanes[LANES];
static unsigned initialized, active_listings;
static uint64_t budget, reserved;
static struct { int used; FILE *fp; uint64_t bytes; } streams[STREAMS];
static pthread_mutex_t mutex = PTHREAD_MUTEX_INITIALIZER;

static int core_error(const okd_err *e) {
    if (!strcmp(e->code,"not_found")) return 404;
    if (!strcmp(e->code,"invalid_argument")) return 404; /* browse parent is a file */
    if (!strcmp(e->code,"conflict")) return 409;
    if (!strcmp(e->code,"no_space")) return 507;
    if (!strcmp(e->code,"io_error") || !strcmp(e->code,"corrupt")) return 500;
    return 503;
}
static int segment(const char *s) {
    return s && valid_name(s) && !strchr(s,'/') && valid_logical_path(s);
}
static int copy_path(char dest[DAV_PATH],const char *path) {
    if (!path || *path!='/') return 400;
    size_t n=strnlen(path,DAV_PATH);
    if (n>=DAV_PATH) return 414;
    if (strstr(path,"//")) return 400;
    if (n>1 && path[n-1]=='/') n--;
    memcpy(dest,path,n); dest[n]=0;
    if (n==1) return 0;
    char *sep=strchr(dest+1,'/');
    if (sep) *sep=0;
    int good=segment(dest+1) && (!sep || valid_logical_path(sep+1));
    if (sep) *sep='/';
    return good ? 0 : 400;
}
/* Core ops emit fields rather than an outer object. Use its linear linked
 * DOM; never look up an array element by repeatedly walking from element 0. */
static int fields(okd_ctx *c,int rc,jnode **doc) {
    *doc=NULL;
    if (rc) return core_error(&c->err);
    if (c->out.b.len>JSON_LIMIT) return 507;
    okd_buf b; buf_init(&b); buf_puts(&b,"{");
    buf_put(&b,c->out.b.p,c->out.b.len); buf_puts(&b,"}");
    *doc=json_parse(b.p,b.len,NULL); buf_free(&b);
    jw_free(&c->out); jw_init(&c->out);
    return *doc ? 0 : 500;
}
static int catalog_row(row *r,const char *name,const char *id) {
    if (!segment(name) || (id && !is_hex_id(id,OKD_ID_HEX))) return 500;
    memset(r,0,sizeof *r); strcpy(r->name,name); if (id) strcpy(r->id,id);
    r->mtime=-1; return 0;
}
static int entry_row(row *r,const jnode *e,const char *id) {
    int rc=catalog_row(r,jstr(e,"name"),id);
    if (rc) return rc;
    long long n;
    if (!jint(jget(jget(e,"attrs"),"mtime"),"seconds",&n)) r->mtime=n;
    const char *kind=jstr(e,"kind"), *sha=jstr(e,"sha256");
    if (kind && !strcmp(kind,"folder")) return 0;
    if (!kind || strcmp(kind,"file") || !is_hex_id(sha,OKD_SHA_HEX) || jint(e,"size",&n) || n<0) return 500;
    r->size=(uint64_t)n; strcpy(r->sha,sha); return 0;
}
static int browse(okd_ctx *c,job *j,const char *dir,const char *rel,const char *wanted) {
    char id[OKD_ID_HEX+1]; strcpy(id,j->self.id); /* self may be overwritten */
    jnode *doc;
    int rc=fields(c,op_browse(c,id,rel),&doc);
    if (rc) return rc;
    const char *name=jstr(doc,"name");
    const jnode *entries=jget(doc,"entries"), *ip=jget(doc,"index_verified"), *hp=jget(doc,"head_proven");
    if (!name || !entries || entries->t!=JN_ARR) rc=500;
    else if (strcmp(name,dir)) rc=409; /* top directory renamed */
    else if (!ip || !ip->b || !hp || !hp->b) rc=503; /* no DAV way to express uncertain currency */
    else if (entries->n>CHILDREN) rc=507;
    else {
        rc=wanted ? 404 : 0;
        for (const jnode *p=entries->kids;p;p=p->next) {
            const char *n=jstr(p,"name");
            if (wanted && (!n || strcmp(n,wanted))) continue;
            rc=entry_row(wanted ? &j->self : &j->child[j->count++],p,id);
            if (rc || wanted) break;
        }
    }
    json_free(doc); return rc;
}
static int lookup(okd_ctx *c,job *j) {
    char path[DAV_PATH]; strcpy(path,j->path+1);
    char *rel=strchr(path,'/'); if (rel) *rel++=0;
    int rc=catalog_row(&j->self,"OKDisk",NULL); j->count=0;
    if (rc) return rc;
    if (j->opening) {
        /* The parent browse below verifies that this id still has the same DAV name. */
        strcpy(j->self.id,j->expected.id);
    } else {
        jnode *doc;
        rc=fields(c,op_status(c),&doc);
        if (rc) return rc;
        const jnode *dirs=jget(doc,"dirs");
        if (!dirs || dirs->t!=JN_ARR) rc=500;
        else if (dirs->n>CHILDREN) rc=507;
        else {
            rc=*path ? 404 : 0;
            for (const jnode *p=dirs->kids;p;p=p->next) {
                const char *name=jstr(p,"name"), *id=jstr(p,"id");
                if (!segment(name)) continue; /* non-DAV directory names have no address */
                if (*path && strcmp(path,name)) continue;
                if (!*path && !j->children) break;
                if (!id) { rc=500; break; }
                rc=catalog_row(*path ? &j->self : &j->child[j->count++],name,id);
                if (rc || *path) break;
            }
        }
        json_free(doc);
        if (rc || !*path) return rc;
    }
    if (rel) {
        char *last=strrchr(rel,'/'); if (last) *last=0;
        rc=browse(c,j,path,last ? rel : "",last ? last+1 : rel);
        if (last) *last='/';
    }
    if (!rc && j->children && !j->self.sha[0]) rc=browse(c,j,path,rel,NULL);
    return rc;
}
static int verify_stage(const char *path,uint64_t bytes,const char *digest) {
    int fd=open(path,O_RDONLY|O_NOFOLLOW|O_CLOEXEC|O_NONBLOCK);
    if (fd<0) return 500;
    int rc=500; struct stat st; okd_sha hash; sha_init(&hash);
    if (!fstat(fd,&st) && S_ISREG(st.st_mode) && (uint64_t)st.st_size==bytes) {
        char buf[65536], hex[65]; ssize_t n;
        while ((n=read(fd,buf,sizeof buf))>0) sha_update(&hash,buf,(size_t)n);
        sha_final_hex(&hash,hex);
        if (!n && !strcmp(hex,digest)) rc=0;
    }
    close(fd); return rc;
}
static int get(okd_ctx *c,job *j,const char *output) {
    const row *r=&j->self, *exp=&j->expected;
    if (strcmp(r->sha,exp->sha) || r->size!=exp->size || r->mtime!=exp->mtime) return 409;
    const char *rel=strchr(j->path+1,'/'); if (!rel) return 409;
    int rc; jnode *doc;
    if (j->ranged) {
        char start[24],last[24],cap[24];
        snprintf(start,sizeof start,"%"PRIu64,j->start);
        snprintf(last,sizeof last,"%"PRIu64,j->start+j->length-1);
        /* Core's cap applies to SOURCE size, not output. RLIMIT_FSIZE below
         * enforces the real slice reservation even on an unexpected full write. */
        snprintf(cap,sizeof cap,"%"PRIu64,r->size);
        rc=fields(c,op_get_range(c,r->id,rel+1,output,start,last,r->sha,cap),&doc);
    } else rc=fields(c,op_get(c,r->id,rel+1,output),&doc);
    if (rc) return rc;
    const char *sha=jstr(doc,"sha256"), *digest=j->ranged ? jstr(doc,"slice_sha256") : sha;
    long long size,first,last;
    if (!sha || strcmp(sha,exp->sha) || jint(doc,"size",&size) || (uint64_t)size!=exp->size) rc=409;
    else if (!is_hex_id(digest,OKD_SHA_HEX) || (j->ranged && (jint(doc,"range_start",&first) ||
             jint(doc,"range_end",&last) || (uint64_t)first!=j->start || (uint64_t)last!=j->start+j->length-1))) rc=500;
    else rc=verify_stage(output,j->length,digest);
    json_free(doc); return rc;
}
static int limit_resource(int which,rlim_t cap) {
    struct rlimit r;
    if (getrlimit(which,&r)) return -1;
    if (r.rlim_cur==RLIM_INFINITY || cap<r.rlim_cur) r.rlim_cur=cap;
    r.rlim_max=r.rlim_cur; return setrlimit(which,&r);
}
static int work(const char *state,lane *s) {
    job *j=s->j;
    signal(SIGALRM,SIG_DFL); signal(SIGXFSZ,SIG_IGN);
    sigset_t mask; sigemptyset(&mask); sigprocmask(SIG_SETMASK,&mask,NULL);
    alarm(ND_JOB_SECONDS);
    if (limit_resource(RLIMIT_CORE,0) || limit_resource(RLIMIT_FSIZE,j->opening ? j->length : 0)) return 503;
#ifdef __linux__
    if (limit_resource(RLIMIT_AS,256u<<20)) return 503;
#endif
    okd_ctx c={.lock_fd=-1}; jw_init(&c.out); buf_init(&c.warnings);
    /* Strict context refuses journal recovery. Hold an extra shared lock to
     * refuse core's legacy automatic exclusive schema upgrade as well. */
    char lock[PATH_MAX];
    if (snprintf(lock,sizeof lock,"%s/okdisk.lock",state)>=(int)sizeof lock) return 500;
    int guard=open(lock,O_RDONLY|O_NOFOLLOW|O_CLOEXEC);
    if (guard<0 || flock(guard,LOCK_SH|LOCK_NB)) return 503;
    if (ctx_open(&c,state,0,0,DB_READ_STRICT)) return core_error(&c.err);
    if (db_exec(&c,"PRAGMA temp_store=MEMORY")) return 500;
    int rc=lookup(&c,j);
    if (!rc && j->opening) rc=get(&c,j,s->body);
    /* Job exits immediately; no core object/lock survives a request. */
    ctx_close(&c); close(guard); jw_free(&c.out); buf_free(&c.warnings);
    return rc;
}

static int byte_send(int fd) {
    char b=1;
#ifdef MSG_NOSIGNAL
    return send(fd,&b,1,MSG_NOSIGNAL)==1 ? 0 : -1;
#else
    return send(fd,&b,1,0)==1 ? 0 : -1; /* SO_NOSIGPIPE installed on Darwin */
#endif
}
/* Remove even the core's unpublished random .tmp after a signal/timeout. */
static int sweep(const char *dir,int keep_body) {
    DIR *d=opendir(dir); if (!d) return -1;
    int fd=dirfd(d);
    if (fd<0) { closedir(d); return -1; }
    int rc=0;
    for (;;) {
        errno=0; struct dirent *de=readdir(d);
        if (!de) { if (errno) rc=-1; break; }
        if (!strcmp(de->d_name,".") || !strcmp(de->d_name,"..") || (keep_body && !strcmp(de->d_name,"body"))) continue;
        if (unlinkat(fd,de->d_name,0)) rc=-1;
    }
    closedir(d); return rc;
}
/* macOS does not implement Linux's RLIMIT_AS. Watch the disposable job's
 * physical footprint there; kqueue wakes immediately on normal job exit. */
#ifdef __APPLE__
static void watch_memory(pid_t child) {
    int q=kqueue();
    struct kevent ev;
    EV_SET(&ev,child,EVFILT_PROC,EV_ADD|EV_ONESHOT,NOTE_EXIT,0,NULL);
    if (q<0 || kevent(q,&ev,1,NULL,0,NULL)<0) {
        kill(child,SIGKILL);
    } else {
        for (;;) {
            struct timespec tick={0,20000000};
            int n=kevent(q,NULL,0,&ev,1,&tick);
            if (n==1) break;
            if (n<0 && errno==EINTR) continue;
            struct rusage_info_v0 info;
            if (n<0 || proc_pid_rusage(child,RUSAGE_INFO_V0,(rusage_info_t *)&info) ||
                info.ri_phys_footprint>(256u<<20)) { kill(child,SIGKILL); break; }
        }
    }
    if (q>=0) close(q);
}
#endif
static void supervisor(lane *s,const char *state,int sock) {
    /* Do not pin any HTTP socket or another supervisor's control channel. */
    if (sock!=3 && dup2(sock,3)<0) _exit(1);
    long n=sysconf(_SC_OPEN_MAX); if (n<0) _exit(1);
    for (long i=4;i<n;i++) close((int)i);
    signal(SIGCHLD,SIG_DFL); signal(SIGTERM,SIG_IGN); signal(SIGINT,SIG_IGN);
    setenv("OKDISK_LOCK_TIMEOUT_MS","1000",1);
    char cmd;
    while (read(3,&cmd,1)==1) {
        pid_t p=fork();
        if (!p) {
            close(3);
            s->j->status=work(state,s);
            _exit(0);
        }
        int st=0; pid_t waited=-1;
#ifdef __APPLE__
        if (p>0) watch_memory(p);
#endif
        if (p>0) do { waited=waitpid(p,&st,0); } while (waited<0 && errno==EINTR);
        if (waited<0 || !WIFEXITED(st) || WEXITSTATUS(st)) s->j->status=503;
        if (sweep(s->dir,!s->j->status && s->j->opening) || byte_send(3)) break;
    }
    sweep(s->dir,0); rmdir(s->dir); _exit(0);
}
static void shutdown_store(void) {
    for (unsigned i=0;i<initialized;i++) if (lanes[i].fd>=0) close(lanes[i].fd);
    /* EOF also cleans up on abrupt server exit. Don't block shutdown on I/O. */
}
/* The core takes a pathname, so all ancestors of the private staging
 * directory must protect the name from replacement by another uid. */
static int trusted_tmp(char *path) {
    for (char *q=path+1;;q++) {
        if (*q && *q!='/') continue;
        char saved=*q; *q=0;
        struct stat st;
        int ok=!lstat(path,&st) && S_ISDIR(st.st_mode) && (st.st_uid==0 || st.st_uid==geteuid()) &&
               (!(st.st_mode&0022) || (st.st_mode&S_ISVTX));
        *q=saved;
        if (!ok || !saved) return ok;
    }
}
int nd_store_init(const char *state,uint64_t max_bytes) {
    if (initialized || !state || !*state || !max_bytes || max_bytes>INT64_MAX ||
        (!geteuid() && !getenv("OKDISK_ALLOW_ROOT"))) return -1;
    struct stat st;
    if (lstat(state,&st) || !S_ISDIR(st.st_mode)) return -1;
    char real[PATH_MAX], tmp[PATH_MAX];
    const char *base=getenv("TMPDIR");
    if (!realpath(state,real) || !realpath(base && *base ? base : "/tmp",tmp) || !trusted_tmp(tmp) || path_is_within(tmp,real)) return -1;
    budget=max_bytes;
    if (atexit(shutdown_store)) return -1;
    for (unsigned i=0;i<LANES;i++) {
        lane *s=&lanes[i];
        if (snprintf(s->dir,sizeof s->dir,"%s/okdisk-dav-XXXXXX",tmp)>=(int)sizeof s->dir || !mkdtemp(s->dir)) goto fail;
        int fds[2]={-1,-1};
        s->j=mmap(NULL,sizeof(job),PROT_READ|PROT_WRITE,MAP_SHARED|MAP_ANON,-1,0);
        if (s->j==MAP_FAILED || snprintf(s->body,sizeof s->body,"%s/body",s->dir)>=(int)sizeof s->body ||
            socketpair(AF_UNIX,SOCK_STREAM,0,fds)) goto fail_lane;
        if (fcntl(fds[0],F_SETFD,FD_CLOEXEC)<0) goto fail_lane;
#ifdef SO_NOSIGPIPE
        int yes=1;
        if (setsockopt(fds[0],SOL_SOCKET,SO_NOSIGPIPE,&yes,sizeof yes) ||
            setsockopt(fds[1],SOL_SOCKET,SO_NOSIGPIPE,&yes,sizeof yes)) goto fail_lane;
#endif
        s->pid=fork();
        if (s->pid<0) goto fail_lane;
        if (!s->pid) supervisor(s,real,fds[1]);
        close(fds[1]); s->fd=fds[0]; initialized++; continue;
fail_lane:
        if (fds[0]>=0) { close(fds[0]); close(fds[1]); }
        if (s->j!=MAP_FAILED) munmap(s->j,sizeof(job));
        rmdir(s->dir); goto fail;
    }
    return 0;
fail:
    shutdown_store(); initialized=0; return -1;
}
/* A lane is owned by one caller at a time. We never queue work behind a
 * slow disk. If the supervisor itself is lost, don't ever reuse its mailbox. */
static lane *take_lane(void) { /* mutex held */
    for (unsigned i=0;i<initialized;i++) if (!lanes[i].busy && lanes[i].fd>=0) {
        lanes[i].busy=1; return &lanes[i];
    }
    return NULL;
}
static void retire_lane(lane *s) {
    close(s->fd); s->fd=-1;
}
static int transact(lane *s) {
    char b; struct pollfd f={.fd=s->fd,.events=POLLIN};
    struct timespec now;
    if (byte_send(s->fd) || clock_gettime(CLOCK_MONOTONIC,&now)) goto lost;
    time_t end=now.tv_sec+ND_JOB_SECONDS+3;
    while (now.tv_sec<end) {
        int rc=poll(&f,1,(int)((end-now.tv_sec)*1000));
        if (rc>0 && recv(s->fd,&b,1,0)==1) return s->j->status;
        if (rc>=0 || errno!=EINTR || clock_gettime(CLOCK_MONOTONIC,&now)) break;
    }
lost:
    retire_lane(s); return 503;
}
static void free_item(nd_item *it) {
    free(it->name); free(it->path); free(it->dir_id); free(it->sha);
}
static void clear_listing(nd_listing *l) {
    free_item(&l->self);
    for (size_t i=0;i<l->count;i++) free_item(&l->children[i]);
    free(l->children); memset(l,0,sizeof *l);
}
void nd_free(nd_listing *l) {
    if (!l || !l->self.name) return;
    clear_listing(l);
    pthread_mutex_lock(&mutex); active_listings--; pthread_mutex_unlock(&mutex);
}
static int item(nd_item *it,const row *r,const char *path) {
    it->name=strdup(r->name); it->path=strdup(path); it->mtime=r->mtime; it->size=r->size;
    it->collection=!r->sha[0]; it->dir_id=r->id[0] ? strdup(r->id) : NULL;
    it->sha=r->sha[0] ? strdup(r->sha) : NULL;
    return (!it->name || !it->path || (r->id[0] && !it->dir_id) || (r->sha[0] && !it->sha)) ? 507 : 0;
}
int nd_lookup(const char *path,int children,nd_listing *l) {
    if (!l) return 500;
    memset(l,0,sizeof *l);
    char canonical[DAV_PATH]; int rc=copy_path(canonical,path); if (rc) return rc;
    pthread_mutex_lock(&mutex);
    lane *s=active_listings<LISTINGS ? take_lane() : NULL;
    if (s) active_listings++;
    pthread_mutex_unlock(&mutex);
    if (!s) return 503;
    job *j=s->j; j->opening=0; j->children=children; strcpy(j->path,canonical);
    rc=transact(s);
    if (!rc) rc=item(&l->self,&j->self,canonical);
    if (!rc && j->count) {
        if (j->count>CHILDREN || !(l->children=calloc(j->count,sizeof(nd_item)))) rc=507;
        while (!rc && l->count<j->count) {
            size_t i=l->count++; char p[DAV_PATH];
            if (snprintf(p,sizeof p,"%s/%s",canonical[1]?canonical:"",j->child[i].name)>=(int)sizeof p) rc=500;
            else rc=item(&l->children[i],&j->child[i],p);
        }
    }
    if (rc) clear_listing(l);
    pthread_mutex_lock(&mutex); if (rc) active_listings--; s->busy=0; pthread_mutex_unlock(&mutex);
    return rc;
}
int nd_open(const nd_item *it,int ranged,uint64_t start,uint64_t length,FILE **out) {
    if (!out) return 500;
    *out=NULL;
    if (!it || it->collection || !is_hex_id(it->dir_id,OKD_ID_HEX) || !is_hex_id(it->sha,OKD_SHA_HEX)) return 409;
    char path[DAV_PATH]; int rc=copy_path(path,it->path); if (rc) return rc;
    if (!strchr(path+1,'/')) return 409;
    if (!ranged) { start=0; length=it->size; }
    else if (!length || start>=it->size || length>it->size-start) return 416;
    if (length>budget || it->size>INT64_MAX) return 413;
    pthread_mutex_lock(&mutex);
    unsigned k=0; while (k<STREAMS && streams[k].used) k++;
    lane *s=(k<STREAMS && length<=budget-reserved) ? take_lane() : NULL;
    if (s) { streams[k].used=1; streams[k].bytes=length; reserved+=length; }
    pthread_mutex_unlock(&mutex);
    if (!s) return 503;
    job *j=s->j; strcpy(j->path,path); j->opening=1; j->children=0; j->ranged=ranged; j->start=start; j->length=length;
    strcpy(j->expected.id,it->dir_id); strcpy(j->expected.sha,it->sha); j->expected.size=it->size; j->expected.mtime=it->mtime;
    rc=transact(s);
    if (!rc) {
        int fd=open(s->body,O_RDONLY|O_CLOEXEC|O_NOFOLLOW|O_NONBLOCK);
        if (unlink(s->body)) { rc=500; retire_lane(s); }
        struct stat st;
        if (fd<0 || fstat(fd,&st) || !S_ISREG(st.st_mode) || (uint64_t)st.st_size!=length) rc=500;
        if (!rc && !(*out=fdopen(fd,"rb"))) rc=500;
        if (rc && fd>=0) close(fd);
    }
    pthread_mutex_lock(&mutex);
    if (rc) {
        /* No acknowledgement of cleanup on a lost channel: keep its byte
         * reservation rather than admit more bytes on a possibly stuck disk. */
        if (s->fd>=0) reserved-=length;
        streams[k].used=0;
    } else streams[k].fp=*out;
    s->busy=0; pthread_mutex_unlock(&mutex); return rc;
}
void nd_close(FILE *fp) {
    if (!fp) return;
    pthread_mutex_lock(&mutex);
    for (unsigned k=0;k<STREAMS;k++) if (streams[k].fp==fp) {
        fclose(fp); reserved-=streams[k].bytes; streams[k].used=0; streams[k].fp=NULL; break;
    }
    pthread_mutex_unlock(&mutex);
}
