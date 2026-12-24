/*
 * Sends requests through the real librados, connected to no cluster, as
 * radosgw sends them: one thread for each argument NAME sends an operation to
 * the object NAME/1, and another to NAME/2 without waiting for its completion.
 * The first is built and then moved, the second built in the place of the
 * first, which is gone by then. They are writes, or reads for a NAME that
 * begins with "read". Each is sent without its body, so that librados itself
 * answers -EINVAL before it looks at the pool. A line "OBJECT RESULT" on stdout
 * says that a call came back.
 */
#include <pthread.h>
#include <stdio.h>
#include <string.h>

struct string {
	const char *data;
	size_t len;
	char local[16];
};

/* An empty ceph::buffer::list. */
struct list {
	void *root, *tail, *carriage;
	unsigned len, num;
};

/* An ObjectOperation is its vtable and its body. */
struct operation {
	void *vtable, *body;
};

extern char always_empty __asm__("_ZN4ceph6buffer7v15_2_04list17always_empty_bptrE");
void make(struct operation *) __asm__("_ZN8librados7v14_2_015ObjectOperationC2Ev");
void move(struct operation *, struct operation *) __asm__("_ZN8librados7v14_2_015ObjectOperationC2EOS1_");
void destroy(struct operation *) __asm__("_ZN8librados7v14_2_015ObjectOperationD2Ev");
void create(struct operation *, int) __asm__("_ZN8librados7v14_2_020ObjectWriteOperation6createEb");
void rmxattr(struct operation *, const char *) __asm__("_ZN8librados7v14_2_020ObjectWriteOperation7rmxattrEPKc");
void exec(struct operation *, const char *, const char *, struct list *)
	__asm__("_ZN8librados7v14_2_015ObjectOperation4execEPKcS3_RN4ceph6buffer7v15_2_04listE");
void assert_exists(struct operation *) __asm__("_ZN8librados7v14_2_015ObjectOperation13assert_existsEv");
int operate(void *, struct string *, struct operation *)
	__asm__("_ZN8librados7v14_2_05IoCtx7operateERKNSt7__cxx1112basic_stringIcSt11char_traitsIcESaIcEEEPNS0_20ObjectWriteOperationE");
int aio_operate(void *, struct string *, void *, struct operation *)
	__asm__("_ZN8librados7v14_2_05IoCtx11aio_operateERKNSt7__cxx1112basic_stringIcSt11char_traitsIcESaIcEEEPNS0_13AioCompletionEPNS0_20ObjectWriteOperationE");
int operate_read(void *, struct string *, struct operation *, struct list *)
	__asm__("_ZN8librados7v14_2_05IoCtx7operateERKNSt7__cxx1112basic_stringIcSt11char_traitsIcESaIcEEEPNS0_19ObjectReadOperationEPN4ceph6buffer7v15_2_04listE");
int aio_operate_read(void *, struct string *, void *, struct operation *, struct list *)
	__asm__("_ZN8librados7v14_2_05IoCtx11aio_operateERKNSt7__cxx1112basic_stringIcSt11char_traitsIcESaIcEEEPNS0_13AioCompletionEPNS0_19ObjectReadOperationEPN4ceph6buffer7v15_2_04listE");

static void build(struct operation *op, const char *name, int n)
{
	struct list input = {.root = &input.root, .tail = &input.root, .carriage = &always_empty};
	make(op);
	if (!strncmp(name, "read", 4)) {
		assert_exists(op);
		exec(op, "rgw", n == 1 ? "bucket_list" : "bi_get", &input);
	} else {
		create(op, 0);
		if (n == 1)
			rmxattr(op, "user.rgw.olh.pending");
		exec(op, "rgw", "bucket_prepare_op", &input);
	}
}

static int send(const char *name, int n, struct string *oid, struct operation *op)
{
	struct list output = {.root = &output.root, .tail = &output.root, .carriage = &always_empty};
	void *ioctx = NULL;
	if (!strncmp(name, "read", 4))
		return n == 1 ? operate_read(&ioctx, oid, op, &output) : aio_operate_read(&ioctx, oid, NULL, op, &output);
	return n == 1 ? operate(&ioctx, oid, op) : aio_operate(&ioctx, oid, NULL, op);
}

static void *thread(void *name)
{
	struct operation built, op;
	for (int n = 1; n <= 2; n++) {
		char object[256];
		if (n == 1) {
			build(&built, name, n);
			move(&op, &built);
			destroy(&built);
		} else {
			build(&op, name, n);
		}
		struct string oid = {.data = object, .len = (size_t)snprintf(object, sizeof object, "%s/%d", (char *)name, n)};
		void *body = op.body;
		op.body = NULL;
		int r = send(name, n, &oid, &op);
		op.body = body;
		printf("%s %d\n", object, r);
		destroy(&op);
	}
	return NULL;
}

int main(int argc, char **argv)
{
	pthread_t threads[16];
	setvbuf(stdout, NULL, _IOLBF, 0);
	for (int i = 1; i < argc && i <= 16; i++)
		if (pthread_create(&threads[i - 1], NULL, thread, argv[i]))
			return 1;
	for (int i = 1; i < argc && i <= 16; i++)
		pthread_join(threads[i - 1], NULL);
	return 0;
}
