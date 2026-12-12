# 使用线上同版基础镜像与独立构建的二进制文件，不继承主进程的探活路径。
ARG NEW_API_IMAGE
FROM ${NEW_API_IMAGE}
COPY fee-reader /fee-reader
USER newapi
HEALTHCHECK --interval=20s --timeout=4s --start-period=5s --retries=3 CMD wget -q -O /dev/null http://127.0.0.1:3000/healthz || exit 1
ENTRYPOINT ["/fee-reader"]
CMD []
