#include <pthread.h>
#include <unistd.h>

static void *worker(void *ignored) {
    usleep(300000);
    return NULL;
}

int main(void) {
    pthread_t tid;
    if (pthread_create(&tid, NULL, worker, NULL) != 0)
        return 1;
    pthread_exit(NULL);
}
