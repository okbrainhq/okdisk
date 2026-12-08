#define _DARWIN_C_SOURCE 1
#define _POSIX_C_SOURCE 200809L
#include "store.h"
#include <assert.h>
#include <fcntl.h>
#include <pthread.h>
#include <stdlib.h>
#include <sqlite3.h>
#include <time.h>
#include <string.h>
#include <sys/file.h>
#include <sys/stat.h>
#include <sys/wait.h>
#include <unistd.h>

#define CHECK(x) do { int status=(x); if (status) {fprintf(stderr,"%s: HTTP %d\n",#x,status); abort();} } while (0)
static nd_item *child(nd_listing *l,const char *name) {
    for(size_t i=0;i<l->count;i++) if(!strcmp(l->children[i].name,name)) return &l->children[i];
    abort();
}
static void content(FILE *f,const char *s) {
    assert(ftell(f)==0);
    for(;*s;s++) assert(fgetc(f)==*s);
    assert(fgetc(f)==EOF && !ferror(f));
}
typedef struct { nd_item *it; uint64_t start; const char *want; } read_args;
static void *parallel_reads(void *arg) {
    read_args *r=arg;
    for (int i=0;i<8;i++) {
        FILE *f=NULL; CHECK(nd_open(r->it,1,r->start,3,&f)); content(f,r->want); nd_close(f);
    }
    return NULL;
}
static void cli(const char *state,const char *op,const char *id,const char *path,const char *arg) {
    pid_t p=fork(); assert(p>=0);
    if (!p) {execl("build/okdiskctl","okdiskctl","--state",state,op,id,path,arg,(char*)NULL); _exit(127);}
    int status; assert(waitpid(p,&status,0)==p && WIFEXITED(status) && !WEXITSTATUS(status));
}
int main(int argc,char **argv) {
    assert(argc==5 || argc==6);
    const char *state=argv[1], *id=argv[2], *src=argv[3];
    CHECK(nd_store_init(state,6)); /* intentionally much smaller than the media object */
    nd_listing l={0}, other={0}; FILE *f=NULL,*g=NULL;
    if (argc==6) { /* Separate build with tight enumeration and wall-clock caps. */
        assert(nd_lookup("/Docs & More/nested",1,&l)==507 && !l.self.name && !l.count);
        char dbpath[4096]; snprintf(dbpath,sizeof dbpath,"%s/okdisk.db",state);
        sqlite3 *db=NULL;
        assert(sqlite3_open(dbpath,&db)==SQLITE_OK && sqlite3_exec(db,"BEGIN EXCLUSIVE",0,0,0)==SQLITE_OK);
        struct timespec before,after; clock_gettime(CLOCK_MONOTONIC,&before);
        assert(nd_lookup("/",1,&l)==503 && !l.self.name);
        clock_gettime(CLOCK_MONOTONIC,&after);
        assert((after.tv_sec-before.tv_sec)<5);
        assert(sqlite3_exec(db,"ROLLBACK",0,0,0)==SQLITE_OK && sqlite3_close(db)==SQLITE_OK);
        CHECK(nd_lookup("/",1,&l)); nd_free(&l);
        puts("metadata cap, worker deadline and recovery: PASS"); return 0;
    }
    CHECK(nd_lookup("/",1,&l)); assert(l.count==1 && !l.self.dir_id && l.self.collection && l.self.mtime==-1);
    assert(!strcmp(l.children[0].path,"/Docs & More") && !strcmp(l.children[0].dir_id,id)); nd_free(&l);
    assert(nd_lookup("/Docs & More/../bad",1,&l)==400 && !l.self.name);
    assert(nd_lookup("/Docs & More/nested/missing",1,&l)==404);
    CHECK(nd_lookup("/Docs & More/nested/",1,&l)); assert(l.self.mtime==1700000001 && l.count==3);
    nd_item *small=child(&l,"small & odd"),*large=child(&l,"large"), *empty=child(&l,"empty");
    assert(!strcmp(small->path,"/Docs & More/nested/small & odd") && small->mtime==1700000000 && small->size==6);
    assert(strlen(small->sha)==64 && large->size==2097152);
    CHECK(nd_open(empty,0,0,0,&f)); content(f,""); nd_close(f);
    assert(nd_open(empty,1,0,0,&f)==416 && !f);
    assert(nd_open(large,0,0,0,&f)==413 && !f);
    assert(nd_open(large,1,UINT64_MAX,2,&f)==416 && !f);
    CHECK(nd_open(large,1,65534,4,&f)); content(f,"qrst");
    assert(nd_open(small,1,0,3,&g)==503 && !g); /* fd still owns its reservation after EOF */
    nd_close(f); CHECK(nd_open(small,0,0,0,&f)); content(f,"abcdef"); nd_close(f);
    pthread_t readers[2]; read_args args[]={{small,0,"abc"},{large,65534,"qrs"}};
    for (int i=0;i<2;i++) assert(!pthread_create(&readers[i],NULL,parallel_reads,&args[i]));
    for (int i=0;i<2;i++) assert(!pthread_join(readers[i],NULL));
    /* A healthy unindexed source still verifies by whole SHA, staging only
     * the selected bytes. Hide the existing scratch index for this operation. */
    char index[4096], hidden[4096];
    snprintf(index,sizeof index,"%s/range-v1",state); snprintf(hidden,sizeof hidden,"%s/index.saved",state);
    assert(!rename(index,hidden)); CHECK(nd_open(large,1,65534,4,&f)); content(f,"qrst"); nd_close(f);
    /* The lazy publisher is capped too. Move its optional directory aside
     * before restoring the original indexed fixture. */
    char lazy[4096]; snprintf(lazy,sizeof lazy,"%s/lazy",state); (void)rename(index,lazy);
    assert(!rename(hidden,index));
    /* Real independent writer between browse and verification; length is unchanged. */
    FILE *in=fopen(src,"wb"); assert(in && fputs("ABCDEF",in)>=0 && !fclose(in));
    cli(state,"put",id,"nested/small & odd",src);
    assert(nd_open(small,1,1,2,&f)==409 && !f);
    assert(nd_open(small,0,0,0,&f)==409 && !f);
    CHECK(nd_lookup(small->path,0,&other)); CHECK(nd_open(&other.self,0,0,0,&f)); content(f,"ABCDEF"); nd_close(f); nd_free(&other);
    /* Corrupt the requested block on the sole scratch replica, keeping its size. */
    char path[4096]; snprintf(path,sizeof path,"%s/objects/%.2s/%s",argv[4],large->sha,large->sha);
    assert(!chmod(path,0600)); int fd=open(path,O_WRONLY); assert(fd>=0);
    /* A full-file hash would reject this seek: prove the indexed read only
     * verifies the touched blocks. Then corrupt a touched block and refuse. */
    assert(pwrite(fd,"x",1,large->size-1)==1);
    CHECK(nd_open(large,1,65534,4,&f)); content(f,"qrst"); nd_close(f);
    assert(pwrite(fd,"x",1,65534)==1); close(fd);
    assert(nd_open(large,1,65534,4,&f)==503 && !f);
    snprintf(path,sizeof path,"%s/okdisk.lock",state); fd=open(path,O_RDWR); assert(fd>=0 && !flock(fd,LOCK_EX));
    assert(nd_lookup(small->path,0,&other)==503); close(fd);
    cli(state,"dir-rename",id,"Renamed",NULL);
    assert(nd_lookup(small->path,0,&other)==404 && nd_open(small,0,0,0,&f)==409);
    CHECK(nd_lookup("/Renamed/nested",1,&other)); assert(other.count==3); nd_free(&other); nd_free(&l);
    puts("native DAV store: PASS");
}
