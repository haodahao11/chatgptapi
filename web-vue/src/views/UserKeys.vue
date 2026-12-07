<template>
  <div class="space-y-6">
    <PagePanel class="border-0 bg-transparent p-0">
      <SettingsUserKeysPanel
        :keyword="userKeyKeyword"
        :user-keys="userKeys"
        :selected-ids="userKeySelectedIds"
        :select-all="userKeySelectAll"
        :selected-count="selectedCount"
        :created-date="createdDate"
        :status-filter="statusFilter"
        :current-page="currentPage"
        :page-size="pageSize"
        :total="total"
        :page-count="pageCount"
        :total-chat-remaining="userKeyTotalChatRemaining"
        :total-image-remaining="userKeyTotalImageRemaining"
        :user-keys-loading="userKeysLoading"
        :user-keys-error="userKeysError"
        :user-key-busy="userKeyBusy"
        :new-user-keys="newUserKeys"
        @load="loadUserKeys"
        @update:keyword="value => userKeyKeyword = value"
        @update:created-date="value => createdDate = value"
        @update:status-filter="value => statusFilter = value"
        @update:page-size="value => pageSize = value"
        @page="setPage"
        @export="exportUserKeys()"
        @import-file="importUserKeys"
        @create="openUserKeyCreateModal"
        @copy="copyUserKey"
        @copy-all="copyAllNewUserKeys"
        @edit="openUserKeyEditModal"
        @toggle="toggleUserKey"
        @delete="deleteUserKey"
        @toggle-select="toggleUserKeySelect"
        @toggle-select-all="toggleUserKeySelectAll"
        @batch-enable="setUserKeysEnabled(true)"
        @batch-disable="setUserKeysEnabled(false)"
        @batch-edit="openUserKeyBatchEditModal"
        @batch-delete="deleteSelectedUserKeys"
        @cooldown-toggle="item => updateImageCooldown(item, { image_cooldown_enabled: !item.image_cooldown_enabled })"
        @cooldown-clear="item => updateImageCooldown(item, { clear_image_cooldown: true })"
        @batch-cooldown-enable="updateImageCooldown(null, { image_cooldown_enabled: true })"
        @batch-cooldown-disable="updateImageCooldown(null, { image_cooldown_enabled: false })"
        @batch-cooldown-clear="updateImageCooldown(null, { clear_image_cooldown: true })"
      />
    </PagePanel>
    <SettingsUserKeyModals
      :modal="userKeyModal"
      :form="userKeyForm"
      :editing-user-key="editingUserKey"
      :busy="userKeyBusy"
      @close="closeUserKeyModal"
      @create="createUserKey"
      @update="updateUserKey"
      @batch-update="batchUpdateUserKeys"
    />
  </div>
</template>

<script setup lang="ts">
import PagePanel from '@/components/ai/PagePanel.vue'
import { usePageRuntime } from '@/composables/usePageRuntime'
import { usePageVisibilityReload } from '@/composables/usePageQuery'
import SettingsUserKeysPanel from '@/views/settings/SettingsUserKeysPanel.vue'
import SettingsUserKeyModals from '@/views/settings/SettingsUserKeyModals.vue'
import { useSettingsUserKeysRuntime } from '@/views/settings/settingsUserKeysRuntime'

defineOptions({ name: 'UserKeys' })
const pageRuntime = usePageRuntime('user-keys')
const userKeysRuntime = useSettingsUserKeysRuntime({ runtime: pageRuntime, requestKey: 'user-keys:list' })
const {
  userKeys, userKeyKeyword, selectedIds: userKeySelectedIds, selectAll: userKeySelectAll,
  selectedCount, createdDate, statusFilter, currentPage, pageSize, total, pageCount, setPage,
  totalChatRemaining: userKeyTotalChatRemaining, totalImageRemaining: userKeyTotalImageRemaining,
  userKeysLoading, userKeysError, userKeyBusy, userKeyModal, editingUserKey, newUserKeys, userKeyForm,
  copyUserKey, copyAllNewUserKeys, openUserKeyCreateModal, openUserKeyEditModal,
  openBatchEditModal: openUserKeyBatchEditModal, closeUserKeyModal, loadUserKeys,
  createUserKey, updateUserKey, batchUpdateUserKeys, toggleUserKey,
  setSelectedEnabled: setUserKeysEnabled, deleteUserKey, deleteSelectedUserKeys,
  updateImageCooldown,
  toggleSelectItem: toggleUserKeySelect, toggleSelectAll: toggleUserKeySelectAll,
  exportUserKeys, importUserKeys,
} = userKeysRuntime

const canReload = () => !userKeyBusy.value && !userKeyModal.value
pageRuntime.onActivate(() => { if (canReload()) void loadUserKeys() })
pageRuntime.onDeactivate(userKeysRuntime.invalidate)
usePageVisibilityReload({
  runtime: pageRuntime,
  invalidate: userKeysRuntime.invalidate,
  reload: loadUserKeys,
  shouldReload: canReload,
})
</script>
