/*
Copyright 2026 The Ceph-CSI Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

/*
#include <features.h>

#ifdef __GLIBC__
#include <malloc.h>

__attribute__((constructor))
static void limit_glibc_memory_arenas(void)
{
    mallopt(M_ARENA_MAX, 2);
}
#endif
*/
import "C"
