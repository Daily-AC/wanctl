#include <stdbool.h>
typedef struct Encoder Encoder;
Encoder *encoder_create(int w, int h);
bool encoder_hardware(Encoder *);
void encoder_close(Encoder *);
bool encode_bgra(Encoder *, void *, bool);
void *output_bytes(Encoder *);
int output_length(Encoder *);

int screen_status(void);
void *screen_open(int *,int *);
bool screen_frame(void *,Encoder *,bool);
void screen_close(void *);
