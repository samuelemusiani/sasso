<script setup lang="ts">
import { ref, computed, watch } from 'vue'
import type { VM } from '@/types'
import { getStatusClass } from '@/const'
import { formatDate, isVMExpired, vmWillExpire } from '@/lib/utils'
import { api } from '@/lib/api'
import { useLoadingStore } from '@/stores/loading'
import { useRouter } from 'vue-router'
import VMStartChecksModal from '@/components/vm/VMStartChecksModal.vue'
import { useVmStartWithChecks } from '@/composables/useVMStartWithChecks'
import ModalAlert from '@/components/ModalAlert.vue'
import { useToastService } from '@/composables/useToast'

const { error: toastError } = useToastService()

const $props = defineProps<{
  vm: VM
}>()

const router = useRouter()
const $emit = defineEmits(['update-vm', 'status-change'])

const possibleExtensions = [1, 2, 3]
const acctuallyPossibleExtensions = computed(() => {
  return vmWillExpire($props.vm.lifetime, possibleExtensions).possible_extend_by
})

const extendBy = ref(1)

watch(
  () => acctuallyPossibleExtensions.value,
  (newVal) => {
    if (!newVal.includes(extendBy.value)) {
      extendBy.value = newVal[0] || 1
    }
  },
  { immediate: true },
)

const loading = useLoadingStore()
const isLoading = (vmId: number, action: string) => loading.is('vm', vmId, action)

const { showModal, modalMissing, preStartVM, confirmStart, cancelStart } = useVmStartWithChecks({
  api,
  loading,
  onStarted: () => $emit('status-change', 'running'),
})

function updateLifetime(extend_by: number) {
  api
    .patch(`/vm/${$props.vm.id}/lifetime`, { extend_by })
    .then(() => {
      $emit('update-vm')
    })
    .catch((err) => {
      console.error('Failed to update VM lifetime:', err)
      console.log('Error response:', err.response.data)
      toastError('Failed to update VM lifetime: ' + err.response?.data)
    })
}

const renaming = ref(false)
const newName = ref('')

const renameTitle = computed(() => {
  switch ($props.vm.status) {
    case 'stopped':
      return 'Rename'
    case 'running':
      return 'Stop the VM to rename it'
    case 'pre-configuring':
    case 'configuring':
      return 'The VM is being configured, wait until it finishes'
    default:
      return 'The VM must be stopped to rename it'
  }
})

function startRename() {
  newName.value = $props.vm.name
  renaming.value = true
}

function renameVM(vmid: number) {
  loading.start('vm', vmid, 'rename')
  api
    .patch(`/vm/${vmid}/name`, { name: newName.value })
    .then(() => {
      renaming.value = false
      $emit('update-vm')
    })
    .catch((err) => {
      console.error('Failed to rename VM:', err)
      toastError('Failed to rename VM: ' + err.response?.data)
    })
    .finally(() => loading.stop('vm', vmid, 'rename'))
}

function stopVM(vmid: number) {
  loading.start('vm', vmid, 'stop')
  api
    .post(`/vm/${vmid}/stop`)
    .then(() => {
      $emit('status-change', 'stopped')
    })
    .catch((err) => console.error('Failed to stop VM:', err))
    .finally(() => loading.stop('vm', vmid, 'stop'))
}

function restartVM(vmid: number) {
  loading.start('vm', vmid, 'restart')
  api
    .post(`/vm/${vmid}/restart`)
    .then(() => {
      $emit('status-change', 'running')
    })
    .catch((err) => console.error('Failed to restart VM:', err))
    .finally(() => loading.stop('vm', vmid, 'restart'))
}

const showDeleteModal = ref(false)
const vmToDelete = ref<number | null>(null)

function preDeleteVM(vmid: number) {
  vmToDelete.value = vmid
  showDeleteModal.value = true
  loading.start('vm', vmid, 'delete')
}

function deleteVM(vmid: number) {
  api
    .delete(`/vm/${vmid}`)
    .then(() => {
      router.push('/vm')
    })
    .catch((err) => {
      console.error('Failed to delete VM:', err)
      toastError('Failed to delete VM: ' + err.response?.data)
    })
}

function cancelDeleteVM(vmid: number) {
  vmToDelete.value = null
  showDeleteModal.value = false
  loading.stop('vm', vmid, 'delete')
}

const disableDelete = computed(() => {
  if ($props.vm.group_role === 'member') return true
  const deleteStates = ['stopped', 'running', 'unknown']

  if (deleteStates.includes($props.vm.status)) return false

  return true
})
</script>

<template>
  <div class="flex flex-col gap-2">
    <div class="mb-4 flex items-center gap-2 text-2xl font-bold">
      <span>Name:</span>
      <template v-if="renaming">
        <input
          v-model="newName"
          type="text"
          maxlength="16"
          class="input input-sm w-48 rounded-lg"
          @keyup.enter="renameVM(vm.id)"
          @keyup.esc="renaming = false"
        />
        <button
          @click="renameVM(vm.id)"
          :disabled="isLoading(vm.id, 'rename')"
          class="btn btn-success btn-outline btn-sm btn-circle"
          title="Save"
        >
          <span v-if="isLoading(vm.id, 'rename')" class="loading loading-spinner loading-xs"></span>
          <IconVue v-else icon="material-symbols:check" class="text-lg" />
        </button>
        <button @click="renaming = false" class="btn btn-ghost btn-sm btn-circle" title="Cancel">
          <IconVue icon="material-symbols:close" class="text-lg" />
        </button>
      </template>
      <template v-else>
        <span>{{ $props.vm.name }}</span>
        <span v-if="vm.group_role !== 'member'" :title="renameTitle">
          <button
            @click="startRename"
            :disabled="vm.status !== 'stopped'"
            class="btn btn-ghost btn-sm btn-circle"
          >
            <IconVue icon="material-symbols:edit" class="text-lg" />
          </button>
        </span>
      </template>
    </div>
    <div class="mb-2 font-semibold text-gray-600">ID: {{ $props.vm.id }}</div>
    <div>Notes: {{ $props.vm.notes }}</div>
    <div class="flex gap-4">
      <div>
        Status:
        <span :class="getStatusClass($props.vm.status)" class="font-semibold capitalize">
          {{ $props.vm.status }}
        </span>
      </div>
      <div class="*:btn-sm col-span-2 grid grid-cols-3 items-center gap-2 xl:col-span-1">
        <button
          v-if="vm.status === 'stopped'"
          @click="preStartVM(vm.id)"
          :disabled="
            isLoading(vm.id, 'start') || isVMExpired(vm.lifetime) || vm.group_role == 'member'
          "
          class="btn btn-success btn-outline col-span-2 rounded-lg"
        >
          <span v-if="isLoading(vm.id, 'start')" class="loading loading-spinner loading-xs"></span>
          <IconVue v-else icon="material-symbols:play-arrow" class="text-lg" />
          <span class="hidden lg:inline">Start</span>
        </button>

        <button
          v-if="vm.status === 'running'"
          @click="stopVM(vm.id)"
          :disabled="isLoading(vm.id, 'stop') || vm.group_role == 'member'"
          class="btn btn-warning btn-outline rounded-lg"
        >
          <span v-if="isLoading(vm.id, 'stop')" class="loading loading-spinner loading-xs"></span>
          <IconVue v-else icon="material-symbols:stop" class="text-lg" />
          <span class="hidden lg:inline">Stop</span>
        </button>

        <button
          v-if="vm.status === 'running'"
          @click="restartVM(vm.id)"
          :disabled="isLoading(vm.id, 'restart') || vm.group_role == 'member'"
          class="btn btn-info btn-outline rounded-lg"
        >
          <span
            v-if="isLoading(vm.id, 'restart')"
            class="loading loading-spinner loading-xs"
          ></span>
          <IconVue v-else icon="codicon:debug-restart" class="text-lg" />
          <span class="hidden lg:inline">Restart</span>
        </button>
      </div>
    </div>
    <div>
      Lifetime:
      <span>
        {{ formatDate($props.vm.lifetime) }}
      </span>
    </div>

    <div
      v-show="
        vmWillExpire(vm.lifetime, possibleExtensions).will_expire && vm.group_role != 'member'
      "
      class="*:btn-sm col-span-2 grid grid-cols-3 items-center gap-2 xl:col-span-1"
    >
      <select class="select" v-model.number="extendBy">
        <option v-for="option in acctuallyPossibleExtensions" :key="option" :value="option">
          {{ option }} month<span v-if="option > 1">s</span>
        </option>
      </select>
      <button @click="updateLifetime(extendBy)" class="btn btn-primary btn-sm rounded-lg">
        <IconVue icon="material-symbols:update" class="text-lg" />
        <span class="hidden md:inline">Extend</span>
      </button>
    </div>

    <div>
      Include Global SSH Keys:
      <span class="font-bold">
        {{ $props.vm.include_global_ssh_keys }}
      </span>
    </div>

    <div>
      Upgrade Packages:
      <span class="font-bold">
        {{ $props.vm.upgrade_packages }}
      </span>
    </div>

    <div class="divider text-error my-4 font-bold">Danger Zone</div>

    <button
      @click="preDeleteVM(vm.id)"
      :disabled="disableDelete || isLoading(vm.id, 'delete')"
      class="btn btn-error btn-outline w-70 rounded-lg"
    >
      <span
        v-if="loading.is('vm', vm.id, 'delete')"
        class="loading loading-spinner loading-xs"
      ></span>
      <IconVue v-else icon="material-symbols:delete" class="text-lg" />
      <span class="hidden lg:inline">Delete</span>
    </button>

    <VMStartChecksModal
      :model-value="showModal"
      :missing="modalMissing"
      :interfaces-href="`${vm.id}/interfaces`"
      @confirm="confirmStart"
      @cancel="cancelStart"
    />

    <!-- Delete modal -->
    <ModalAlert
      :model-value="showDeleteModal"
      title="Delete VM"
      positiveText="Delete VM"
      negativeText="Cancel action"
      positiveBtnClass="btn-error"
      @positive="deleteVM(vmToDelete!)"
      @negative="cancelDeleteVM(vmToDelete!)"
    >
      <p>Are you sure you want to delete this VM? This action cannot be undone.</p>
    </ModalAlert>
    <!-- End of Delete modal -->
  </div>
</template>
