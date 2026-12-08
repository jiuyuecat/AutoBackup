<script setup lang="ts">
import { computed } from 'vue'
import { useRoute } from 'vue-router'
import TaskWizard from '../components/TaskWizard.vue'

const route = useRoute()

const isEdit = computed(() => route.name === 'task-edit')
const taskID = computed(() => (typeof route.params.id === 'string' ? route.params.id : ''))
</script>

<template>
  <TaskWizard
    :key="`${isEdit ? 'edit' : 'new'}-${taskID}`"
    :mode="isEdit ? 'edit' : 'create'"
    :task-id="taskID"
  />
</template>
