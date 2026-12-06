import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import {
  checkGeodataVersion,
  jobActive,
  maintenanceAccessExpired,
  readMaintenance,
  setGeodataAuto,
  startMaintenance,
} from '~/utils/router-maintenance'

export function useGeodataVersionCheck() {
  const client = useQueryClient()
  return useMutation({
    mutationKey: ['geodata-version-check'],
    mutationFn: checkGeodataVersion,
    onSuccess: (result) => {
      client.setQueryData(['router-maintenance'], (previous: typeof result | undefined) => ({ ...previous, ...result }))
    },
  })
}

export function useGeodataAuto() {
  const client = useQueryClient()
  return useMutation({
    mutationKey: ['geodata-auto-set'],
    mutationFn: (input: { enabled: boolean; intervalHours: number }) =>
      setGeodataAuto(input.enabled, input.intervalHours),
    onSuccess: (result) => {
      client.setQueryData(['router-maintenance'], (previous: typeof result | undefined) => ({ ...previous, ...result }))
      client.invalidateQueries({ queryKey: ['router-maintenance'] })
    },
  })
}

export function useRouterMaintenanceQuery(enabled = true) {
  return useQuery({
    queryKey: ['router-maintenance'],
    enabled,
    queryFn: readMaintenance,
    staleTime: 30000,
    retry: false,
    refetchInterval: (query) =>
      !maintenanceAccessExpired(query.state.error) &&
      (jobActive(query.state.data?.job) ||
        query.state.data?.cores?.phase === 'switching' ||
        query.state.data?.job?.code === 'apply_unconfirmed')
        ? 2000
        : false,
  })
}

export function useRouterMaintenance() {
  const client = useQueryClient()
  const query = useRouterMaintenanceQuery()
  const mutation = useMutation({
    mutationFn: startMaintenance,
    onSuccess: (result) => {
      client.setQueryData(['router-maintenance'], (previous: typeof result | undefined) => ({ ...previous, ...result }))
      client.invalidateQueries({ queryKey: ['router-maintenance'] })
    },
  })
  return {
    query,
    mutation,
    busy:
      mutation.isPending ||
      jobActive(query.data?.job) ||
      query.data?.cores?.phase === 'switching' ||
      query.data?.job?.code === 'apply_unconfirmed',
  }
}
