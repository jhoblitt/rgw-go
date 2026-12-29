/*
 * LD_PRELOAD for a real rgw-go: while the file $HOLD_ANSWER_WHILE exists, the
 * answer to a write of an object whose name begins with $HOLD_ANSWER_TO waits
 * in the process. It answers nothing itself: the write reached RADOS
 * unchanged, and rgw-go gets RADOS's own answer once the file is gone. Every
 * other operation goes on. The file with ".held" after its name appears when
 * an answer waits.
 */
#define _GNU_SOURCE
#include <dlfcn.h>
#include <pthread.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>
#include <unistd.h>

typedef void *completion;
typedef void (*callback)(completion, void *);

/* What rgw-go gave librados to call once an operation is answered. */
struct answer {
	completion c;
	callback cb;
	void *arg;
};

enum { most = 16 };
static pthread_mutex_t mu = PTHREAD_MUTEX_INITIALIZER;
static completion held[most];

static void *next(const char *symbol)
{
	void *p = dlsym(RTLD_NEXT, symbol);
	if (!p) {
		fprintf(stderr, "holdanswer: no %s to call\n", symbol);
		_exit(1);
	}
	return p;
}

/* swap puts to in the place of from, and says whether there was one. */
static int swap(completion from, completion to)
{
	int i;
	pthread_mutex_lock(&mu);
	for (i = 0; i < most && held[i] != from; i++)
		;
	if (i < most)
		held[i] = to;
	pthread_mutex_unlock(&mu);
	return i < most;
}

static void *hold(void *p)
{
	struct answer *a = p;
	const char *file = getenv("HOLD_ANSWER_WHILE");
	char name[4096];
	snprintf(name, sizeof name, "%s.held", file);
	FILE *f = fopen(name, "w");
	if (f)
		fclose(f);
	while (!access(file, F_OK))
		nanosleep(&(struct timespec){.tv_nsec = 10 * 1000 * 1000}, NULL);
	a->cb(a->c, a->arg);
	free(a);
	return NULL;
}

static void answered(completion c, void *p)
{
	struct answer *a = p;
	pthread_t thread;
	a->c = c;
	if (swap(c, NULL) && !pthread_create(&thread, NULL, hold, a)) {
		pthread_detach(thread);
		return;
	}
	a->cb(c, a->arg);
	free(a);
}

int rados_aio_create_completion2(void *arg, callback cb, completion *c)
{
	int (*create)(void *, callback, completion *) = next("rados_aio_create_completion2");
	struct answer *a = malloc(sizeof *a);
	if (!a)
		abort();
	*a = (struct answer){.cb = cb, .arg = arg};
	return create(a, answered, c);
}

static void sending(completion c, const char *oid)
{
	const char *to = getenv("HOLD_ANSWER_TO"), *file = getenv("HOLD_ANSWER_WHILE");
	if (to && file && !strncmp(oid, to, strlen(to)) && !access(file, F_OK) && !swap(NULL, c))
		abort();
}

int rados_aio_write_op_operate(void *op, void *io, completion c, const char *oid, time_t *mtime, int flags)
{
	int (*operate)(void *, void *, completion, const char *, time_t *, int) = next("rados_aio_write_op_operate");
	sending(c, oid);
	return operate(op, io, c, oid, mtime, flags);
}

int rados_aio_write_op_operate2(void *op, void *io, completion c, const char *oid, struct timespec *mtime, int flags)
{
	int (*operate)(void *, void *, completion, const char *, struct timespec *, int) = next("rados_aio_write_op_operate2");
	sending(c, oid);
	return operate(op, io, c, oid, mtime, flags);
}
